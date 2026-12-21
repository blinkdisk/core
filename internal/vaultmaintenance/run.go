package vaultmaintenance

import (
	"context"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot/snapshotgc"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"
)

// Check publishes only confirmed installations, at most once per day. Schedule
// evaluation uses the local eligibility record even when publication fails.
func (m *Manager) Check(ctx context.Context) error {
	if !m.op.TryLock() {
		return nil
	}
	defer m.op.Unlock()
	ctx = bdc.RequireCompleteListing(ctx)
	if err := m.checkCloud(ctx); err != nil {
		return err
	}
	m.spaceFull.Store(false)
	if !m.eligible.Load() {
		return nil
	}
	s, err := m.read(ctx, m.dr)
	if err != nil || s.Mode == External {
		return err
	}
	labels := deviceLabels()
	labels["id"] = m.local.ID
	md, err := m.dr.FindManifests(ctx, labels)
	if err != nil {
		return err
	}
	if len(md) == 1 && m.dr.Time().Sub(md[0].ModTime) < 24*time.Hour {
		return nil
	}
	return repo.WriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceDevice"}, m.register)
}

func (m *Manager) BeginManual(ctx context.Context) error {
	s, err := m.Status(ctx)
	if err != nil {
		return err
	}
	if s.Issue == "cloudUpdate" {
		return bdc.ErrUnverifiedListing
	}
	if !s.ThisComputer {
		return ErrOwner
	}
	if s.Busy || !m.running.CompareAndSwap(false, true) {
		return ErrBusy
	}
	return nil
}

func (m *Manager) CancelManual() { m.running.Store(false) }

// Recheck references after an incomplete restore before allowing another
// compaction. A failed check blocks scheduled work until a manual retry.
func (m *Manager) RequireVerification() {
	if m != nil {
		m.recheck.Store(true)
	}
}

func (m *Manager) verify(ctx context.Context, s *state, manual bool) error {
	suspect := s.InvalidIndex || m.indexProblem.Load()
	if suspect && !manual {
		return ErrIndex
	}
	cloud := m.dr.BlobReader().ConnectionInfo().Type == "bdc"
	recheck := m.recheck.Swap(false)
	if suspect || recheck || cloud && (!m.verified.Load() || !m.owns(s)) {
		if err := snapshotgc.VerifyReferences(ctx, m.dr); err != nil {
			m.recheck.Store(true)
			if errors.Is(err, object.ErrObjectNotFound) || errors.Is(err, content.ErrContentNotFound) {
				m.setIndexProblem(ctx, true)
				return errors.Wrap(ErrIndex, "cannot verify snapshot references")
			}
			return err
		}
		m.setIndexProblem(ctx, false)
		m.verified.Store(true)
		s.InvalidIndex = false
	}
	return nil
}

func (m *Manager) Run(ctx context.Context, mode maintenance.Mode) error {
	if mode == maintenance.ModeAuto && !m.running.CompareAndSwap(false, true) {
		return ErrBusy
	}
	defer m.running.Store(false)

	err := m.exclusive(ctx, nil, func(ctx context.Context, s *state) error {
		if err := m.verify(ctx, s, mode == maintenance.ModeFull); err != nil {
			return err
		}
		if !m.owns(s) {
			if mode != maintenance.ModeAuto {
				return ErrOwner
			}
			if !m.canTransfer(s) || !s.overdue(m.dr.Time()) {
				return nil
			}
			s.Owner, s.OwnerID = m.profile(), m.local.ID
			s.params.Owner = s.Owner
			s.resetFailures()
			if err := repo.WriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceTransfer"}, func(ctx context.Context, w repo.RepositoryWriter) error {
				if err := maintenance.SetParams(ctx, w, s.params); err != nil {
					return err
				}
				if err := m.register(ctx, w); err != nil {
					return err
				}
				return s.preference.save(ctx, w)
			}); err != nil {
				return err
			}
			if err := m.verifyWrite(ctx, s); err != nil {
				return err
			}
		}
		return m.perform(ctx, mode, s)
	})
	m.clockSkew.Store(errors.Is(err, ErrClock))
	m.spaceFull.Store(errors.Is(err, blob.ErrStorageFull))
	m.failed.Store(err != nil && !errors.Is(err, ErrOwner) && !errors.Is(err, ErrBusy))
	return err
}

func (s *state) resetFailures() {
	s.FullFailures, s.QuickFailures = 0, 0
	s.FullMissed, s.QuickMissed = time.Time{}, time.Time{}
}

func (s *state) report(ran maintenance.Mode, err error, now time.Time) {
	if ran == maintenance.ModeFull {
		if err != nil {
			if s.FullFailures == 0 {
				s.FullMissed = s.schedule.NextFullMaintenanceTime
				if s.FullMissed.IsZero() || s.FullMissed.After(now) {
					s.FullMissed = now
				}
			}
			s.FullFailures++
			return
		}
		s.LastFull = now
		s.FullFailures = 0
		s.FullMissed = time.Time{}
	} else {
		if err != nil {
			if s.QuickFailures == 0 {
				s.QuickMissed = s.schedule.NextQuickMaintenanceTime
				if s.QuickMissed.IsZero() || s.QuickMissed.After(now) {
					s.QuickMissed = now
				}
			}
			s.QuickFailures++
			return
		}
		s.LastQuick = now
		s.QuickFailures = 0
		s.QuickMissed = time.Time{}
	}
}

func (m *Manager) perform(ctx context.Context, mode maintenance.Mode, s *state) error {
	ran := maintenance.ModeNone
	runErr := repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "vaultMaintenance"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		var err error
		ran, err = snapshotmaintenance.RunWithResult(ctx, w, mode, false, maintenance.SafetyFull)
		return err
	})
	if runErr == nil && ran == maintenance.ModeNone {
		// A local Kopia process can already hold the config lock. Back off
		// when work remains due instead of immediately scheduling it again.
		next, err := maintenance.TimeToAttemptNextMaintenance(ctx, m.dr)
		if err != nil {
			return err
		}
		if mode == maintenance.ModeFull || (!next.IsZero() && !next.After(m.dr.Time())) {
			return ErrBusy
		}
		return nil
	}
	// A failed write session, interrupted run, and a lock miss must never be
	// reported as a successful run merely because Kopia advanced its schedule.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(runErr, object.ErrObjectNotFound) || errors.Is(runErr, content.ErrContentNotFound) {
		s.InvalidIndex = true
		m.setIndexProblem(ctx, true)
	}
	if ran == maintenance.ModeNone && runErr != nil {
		ran = mode
		if mode == maintenance.ModeAuto && s.params.FullCycle.Enabled && !m.dr.Time().Before(s.schedule.NextFullMaintenanceTime) {
			ran = maintenance.ModeFull
		}
	}
	s.report(ran, runErr, m.dr.Time())
	s.Version = 1
	s.OwnerID = m.local.ID
	err := repo.WriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceResult"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		if err := m.register(ctx, w); err != nil {
			return err
		}
		return s.preference.save(ctx, w)
	})
	if runErr != nil {
		return runErr
	}
	return err
}
