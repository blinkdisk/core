package vaultmaintenance

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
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
	Recover  string `json:"recover"`
	Full     *Cycle `json:"full,omitempty"`
	Quick    *Cycle `json:"quick,omitempty"`
}

func (s *state) revision() string {
	return digest([]any{s.params, s.Mode, s.OwnerID, s.Version, s.AllowHandoff})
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
	if m.clockSkew.Load() {
		status.Issue = "clock"
	}
	if m.spaceFull.Load() {
		status.Issue = "storageFull"
	}
	if m.indexProblem.Load() || s.InvalidIndex {
		status.Issue = "index"
	}
	if !status.Running {
		claims, err := blob.ListAllBlobs(bdc.RequireCompleteListing(ctx), m.dr.BlobReader(), claimPrefix)
		if errors.Is(err, bdc.ErrUnverifiedListing) {
			status.Issue = "cloudUpdate"
			status.Coordinated = false
			err = nil
		}
		if err != nil {
			return nil, err
		}
		status.Busy = len(claims) > 0
		status.Recover = recoveryToken(claims, now)
	}
	status.Attention = !status.Running && (s.repeatedFailure() || status.Issue != "" || status.Recover != "" ||
		(status.Overdue && !status.Busy && (!m.canTransfer(s) || status.Failed)))
	return status, nil
}

func updateCycle(p *maintenance.CycleParams, next *time.Time, c *Cycle, now time.Time) error {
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
		// A date beyond the current interval may be an explicit Kopia pause.
		if next.IsZero() || !p.Enabled && !next.After(now) {
			*next = now.Add(interval)
		} else if !next.After(now.Add(p.Interval)) {
			*next = next.Add(interval - p.Interval)
		}
	}
	p.Enabled = c.Enabled
	p.Interval = interval
	return nil
}

func (m *Manager) Update(ctx context.Context, c Change) error {
	if c.Recover != "" && (!c.Confirm || c.DeviceID != m.local.ID || c.Import ||
		(c.Mode != Manual && (c.Mode != Automatic || !m.eligible.Load())) || c.Full != nil || c.Quick != nil) {
		return ErrInvalid
	}
	err := m.exclusive(ctx, &c, func(ctx context.Context, s *state) error {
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
		if c.DeviceID != "" && (c.DeviceID != s.OwnerID || c.Recover != "") {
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
			if c.Recover != "" {
				m.RequireVerification()
			}
			if err := m.verify(ctx, s, c.DeviceID == m.local.ID); err != nil {
				return err
			}
			s.OwnerID, s.Owner = devices[i].ID, devices[i].Profile
			s.params.Owner = s.Owner
			s.resetFailures()
		}
		if s.Version == 0 {
			s.Version = 1
			if s.Since.IsZero() {
				s.Since = m.dr.Time()
			}
		}
		if err := updateCycle(&s.params.QuickCycle, &s.schedule.NextQuickMaintenanceTime, c.Quick, m.dr.Time()); err != nil {
			return err
		}
		if err := updateCycle(&s.params.FullCycle, &s.schedule.NextFullMaintenanceTime, c.Full, m.dr.Time()); err != nil {
			return err
		}
		return repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceSettings"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
			changedCycles := s.params.QuickCycle != previous.QuickCycle || s.params.FullCycle != previous.FullCycle
			if s.params.Owner != previous.Owner || changedCycles {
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
	m.clockSkew.Store(errors.Is(err, ErrClock))
	m.spaceFull.Store(errors.Is(err, blob.ErrStorageFull))
	return err
}
