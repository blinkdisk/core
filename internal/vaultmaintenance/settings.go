package vaultmaintenance

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/maintenance"
)

type Cycle struct {
	Enabled bool  `json:"enabled"`
	Seconds int64 `json:"seconds"`
}

type Status struct {
	Revision     string    `json:"revision"`
	Mode         string    `json:"mode"`
	Owner        string    `json:"owner"`
	OwnerID      string    `json:"ownerId,omitempty"`
	LocalID      string    `json:"localId"`
	Devices      []Device  `json:"devices"`
	ThisComputer bool      `json:"thisComputer"`
	Eligible     bool      `json:"eligible"`
	Coordinated  bool      `json:"coordinated"`
	Overdue      bool      `json:"overdue"`
	Running      bool      `json:"running"`
	Busy         bool      `json:"busy"`
	Conflict     bool      `json:"conflict,omitempty"`
	Recover      string    `json:"recover,omitempty"`
	Failed       bool      `json:"failed"`
	Issue        string    `json:"issue,omitempty"`
	Legacy       bool      `json:"legacy"`
	Imported     bool      `json:"imported"`
	Attention    bool      `json:"attention"`
	Full         Cycle     `json:"full"`
	Quick        Cycle     `json:"quick"`
	LastFull     time.Time `json:"lastFull,omitzero"`
	LastQuick    time.Time `json:"lastQuick,omitzero"`
	NextFull     time.Time `json:"nextFull,omitzero"`
	NextQuick    time.Time `json:"nextQuick,omitzero"`
}

type Change struct {
	Revision string `json:"revision"`
	Import   bool   `json:"import"`
	Mode     string `json:"mode"`
	DeviceID string `json:"deviceId"`
	Confirm  bool   `json:"confirm"`
	Resolve  bool   `json:"resolve"`
	Recover  string `json:"recover"`
	Full     *Cycle `json:"full,omitempty"`
	Quick    *Cycle `json:"quick,omitempty"`
}

func (s *state) revision() string {
	return digest([]any{s.params, s.Mode, s.OwnerID, s.Version, s.AllowHandoff, s.conflicts})
}

func cycle(p maintenance.CycleParams) Cycle {
	return Cycle{p.Enabled, int64(p.Interval / time.Second)}
}

func (m *Manager) Status(ctx context.Context) (*Status, error) {
	s, err := m.read(ctx, m.dr)
	if err != nil {
		return nil, err
	}
	devices, err := m.devices(ctx, m.dr)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(devices[1:], func(a, b Device) int { return b.LastSeen.Compare(a.LastSeen) })
	now := m.dr.Time()
	status := &Status{
		Revision:     s.revision(),
		Mode:         s.Mode,
		Owner:        s.Owner,
		OwnerID:      s.OwnerID,
		LocalID:      m.local.ID,
		Devices:      devices,
		ThisComputer: m.owns(s),
		Eligible:     m.eligible.Load(),
		Coordinated:  m.coordinated(s),
		Overdue:      s.overdue(now),
		Running:      m.running.Load(),
		Conflict:     s.conflicts != "",
		Failed: s.params.FullCycle.Enabled && s.FullFailures > 0 ||
			s.params.QuickCycle.Enabled && s.QuickFailures > 0 || m.failed.Load(),
		Legacy:    s.OwnerID == "" && m.native && !s.AllowHandoff && s.Mode != External,
		Imported:  !m.native,
		Full:      cycle(s.params.FullCycle),
		Quick:     cycle(s.params.QuickCycle),
		LastFull:  s.LastFull,
		LastQuick: s.LastQuick,
		NextFull:  s.schedule.NextFullMaintenanceTime,
		NextQuick: s.schedule.NextQuickMaintenanceTime,
	}
	defaults := maintenance.DefaultParams()
	if status.Full.Seconds <= 0 && !status.Full.Enabled {
		status.Full.Seconds = cycle(defaults.FullCycle).Seconds
	}
	if status.Quick.Seconds <= 0 && !status.Quick.Enabled {
		status.Quick.Seconds = cycle(defaults.QuickCycle).Seconds
	}
	if status.Imported && s.Version == 0 && s.Owner == m.profile() && !m.importReviewed.Load() &&
		(status.Full.Enabled || status.Quick.Enabled) {
		// Before opt-in was introduced, the matching profile alone allowed
		// BlinkDisk to run maintenance for a Kopia repository.
		status.Issue = "reviewKopia"
	}
	if status.Conflict {
		status.Issue = "conflict"
	}
	if m.clockSkew.Load() {
		status.Issue = "clock"
	}
	if m.storageRetryAt.Load() != 0 {
		status.Issue = "storageFull"
	}
	if m.indexProblem.Load() || s.InvalidIndex && s.Mode != External {
		status.Issue = "index"
	}
	if !status.Running {
		claims, warnings, err := listClaims(ctx, m.dr.BlobReader())
		if errors.Is(err, bdc.ErrUnverifiedListing) {
			status.Issue = "cloudUpdate"
			status.Coordinated = false
			err = nil
		}
		if err != nil {
			return nil, err
		}
		if len(warnings) != 0 && s.Mode != External {
			status.Issue = "index"
			status.Failed = true
		}
		status.Busy = len(claims) > 0
		status.Recover = recoveryToken(claims, now)
	}
	if m.local.ID == "" || m.profileIssue.Load() {
		status.Issue = "profile"
	}
	needsHandoff := !status.ThisComputer && !m.canTransfer(s)
	if needsHandoff && status.Coordinated && s.Mode == Automatic && !status.Eligible {
		// A computer used only to restore files shouldn't prompt for a
		// manual takeover while another recent backup computer can do it.
		needsHandoff = !slices.ContainsFunc(devices[1:], func(d Device) bool {
			age := now.Sub(d.LastSeen)
			return d.ID != s.OwnerID && d.Eligible && age >= -5*time.Minute && age <= 24*time.Hour
		})
	}
	status.Attention = !status.Running && (status.Issue != "" || status.Recover != "" ||
		!status.Busy && (s.repeatedFailure() || status.Overdue && (needsHandoff || status.Failed)))
	return status, nil
}

func updateCycle(p *maintenance.CycleParams, next, planned *time.Time, c *Cycle, now time.Time) error {
	if c == nil || *c == cycle(*p) {
		return nil
	}
	// A Kopia import can have an interval outside the desktop input range.
	// Keep it intact when the user changes only the enabled flag.
	interval := p.Interval
	if c.Seconds != cycle(*p).Seconds || interval <= 0 {
		if c.Seconds < 60 || c.Seconds > 365*24*60*60 {
			return ErrInvalid
		}
		interval = time.Duration(c.Seconds) * time.Second
	}
	if c.Enabled {
		// Kopia stores pauses and ordinary deadlines in the same field.
		// Only move a future deadline we can identify as our own.
		switch {
		case next.IsZero() || !p.Enabled && !next.After(now):
			*next = now.Add(interval)
			*planned = *next
		case next.After(now) && next.Equal(*planned):
			*next = next.Add(interval - p.Interval)
			if next.Before(now) {
				// Changing the interval cannot make a current owner a week late.
				*next = now
			}
			*planned = *next
		}
	}
	p.Enabled = c.Enabled
	p.Interval = interval
	return nil
}

func (m *Manager) Update(ctx context.Context, c Change) error {
	if (c.Recover != "" || c.Resolve) && (!c.Confirm || c.DeviceID != m.local.ID || c.Import ||
		(c.Mode != Manual && (c.Mode != Automatic || !m.eligible.Load())) || c.Full != nil || c.Quick != nil) {
		return ErrInvalid
	}
	err := m.exclusive(ctx, &c, func(ctx context.Context, s *state) error {
		if c.Resolve != (s.conflicts != "") {
			return ErrConflict
		}
		if c.Import {
			// Re-importing a vault must not override its existing shared decision.
			if s.Version != 0 || m.native {
				return nil
			}
			if c.Mode != Automatic || !c.Confirm || c.DeviceID != "" || c.Quick != nil || c.Full != nil {
				return ErrInvalid
			}
		} else if c.Revision != s.revision() {
			return ErrConflict
		}
		if s.Mode == External && !c.Confirm {
			return ErrConfirm
		}
		suspect := s.quarantined || s.InvalidIndex || m.indexProblem.Load()
		if suspect && (!c.Confirm || c.DeviceID != m.local.ID) {
			// Don't write ordinary preferences through an index that another
			// computer has reported as incomplete.
			return ErrIndex
		}

		previous := *s.params
		if s.Mode == External && c.Mode == Automatic && c.Confirm {
			s.AllowHandoff = true
		}
		if c.Mode != "" {
			s.Mode = c.Mode
		}
		switch s.Mode {
		case Manual:
			if c.DeviceID == "" && s.OwnerID == "" {
				return ErrInvalid
			}
		case Automatic:
			if c.DeviceID != "" && (c.DeviceID != m.local.ID || !m.eligible.Load()) {
				return ErrInvalid
			}
		case External:
			if c.DeviceID != "" || c.Quick != nil || c.Full != nil {
				return ErrInvalid
			}
			s.OwnerID = ""
			s.AllowHandoff = false
		default:
			return ErrInvalid
		}
		if c.DeviceID != "" && (c.DeviceID != s.OwnerID || c.Recover != "" || c.Resolve || suspect) {
			if !c.Confirm {
				return ErrConfirm
			}
			devices, err := m.devices(ctx, m.dr)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(devices, func(d Device) bool { return d.ID == c.DeviceID })
			if i < 0 {
				return ErrInvalid
			}
			if c.Recover != "" || c.Resolve {
				m.RequireVerification()
			}
			if err := m.verify(ctx, s, c.DeviceID == m.local.ID); err != nil {
				return err
			}
			s.OwnerID, s.Owner = devices[i].ID, devices[i].Profile
			s.conflicts = ""
			s.params.Owner = s.Owner
			s.resetFailures()
		}
		if s.Version == 0 {
			s.Version = 1
			if s.Since.IsZero() {
				s.Since = m.dr.Time()
			}
		}
		if err := updateCycle(&s.params.QuickCycle, &s.schedule.NextQuickMaintenanceTime, &s.PlannedQuick, c.Quick, m.dr.Time()); err != nil {
			return err
		}
		if err := updateCycle(&s.params.FullCycle, &s.schedule.NextFullMaintenanceTime, &s.PlannedFull, c.Full, m.dr.Time()); err != nil {
			return err
		}
		return repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceSettings"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
			changedCycles := s.params.QuickCycle != previous.QuickCycle || s.params.FullCycle != previous.FullCycle
			if c.Resolve || s.params.Owner != previous.Owner || changedCycles {
				if err := maintenance.SetParams(ctx, w, s.params); err != nil {
					return err
				}
			}
			if m.owns(s) {
				s.OwnerID = m.local.ID
				if err := m.register(ctx, w); err != nil {
					return err
				}
			}
			if err := s.preference.save(ctx, w); err != nil {
				return err
			}
			if !changedCycles {
				return nil
			}
			// The schedule is a separate blob. Don't move it if writing the
			// settings fails (for example, when storage is full).
			if err := w.Flush(ctx); err != nil {
				return err
			}
			return maintenance.SetSchedule(ctx, w, s.schedule)
		})
	})
	m.recordWriteResult(err)
	return err
}
