package vaultmaintenance

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/snapshot/snapshotgc"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"
)

// Check publishes only confirmed installations, at most once per day. Schedule
// evaluation uses the local eligibility record even when publication fails.
func (m *Manager) Check(ctx context.Context) error {
	if m.local.ID == "" {
		return ErrProfile
	}
	if m.pendingWarning.Load() {
		// A restore-only installation may never run maintenance locally.
		// Don't drop its warning if a settings refresh is still finishing.
		m.background.Lock()
	} else if m.running.Load() || !m.background.TryLock() {
		return nil
	}
	defer m.background.Unlock()
	ctx = bdc.RequireCompleteListing(ctx)
	if err := m.checkStorage(ctx); err != nil {
		return err
	}
	if err := m.cleanupInterrupted(ctx); err != nil {
		return err
	}
	if !m.eligible.Load() && !m.pendingWarning.Load() {
		return nil
	}
	s, err := m.read(ctx, m.dr)
	if err != nil || s.Mode == External {
		return err
	}
	if m.pendingWarning.Load() {
		return repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceWarning"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
			return m.publishWarning(ctx, w.BlobStorage())
		})
	}
	if !m.eligible.Load() || m.indexProblem.Load() || s.InvalidIndex {
		return nil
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
	claims, warnings, err := listClaims(ctx, m.dr.BlobReader())
	if err != nil || len(warnings) != 0 || len(claims) != 0 {
		return err
	}
	return repo.WriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceDevice"}, m.register)
}

func (m *Manager) BeginManual(ctx context.Context) error {
	if m.local.ID == "" {
		return ErrProfile
	}
	if !m.tryLockIdle() {
		return ErrBusy
	}
	defer m.unlockOperation()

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
	if m != nil && m.local.ID != "" && m.recheck.Add(1) == 1 {
		m.persistCheck(context.Background())
	}
}

// ReportMissingReference queues a shared warning even on a restore-only
// computer. The maintenance worker performs the network write.
func (m *Manager) ReportMissingReference(ctx context.Context) {
	if m == nil || m.local.ID == "" {
		return
	}
	if err := m.checkDrive(ctx); err != nil {
		m.RequireVerification()
		return
	}
	m.profileMu.Lock()
	m.recheck.Add(1)
	m.indexProblem.Store(true)
	m.pendingWarning.Store(true)
	m.profileMu.Unlock()
	m.persistCheck(context.Background())
	m.RequestCheck()
}

func (m *Manager) verify(ctx context.Context, s *state, manual bool) error {
	suspect := s.InvalidIndex || s.quarantined || m.indexProblem.Load()
	if suspect && !manual {
		return ErrIndex
	}
	if suspect || m.recheck.Load() != 0 || s.interrupted || !m.owns(s) {
		return m.verifyReferences(ctx, s)
	}
	return nil
}

func (m *Manager) verifyReferences(ctx context.Context, s *state) error {
	recheck := m.recheck.Load()
	if err := snapshotgc.VerifyReferencesAndPacks(ctx, m.dr); err != nil {
		if snapshotgc.IsMissingReference(err) {
			if !s.quarantined {
				m.ReportMissingReference(ctx)
			}
			return errors.Wrap(ErrIndex, "cannot verify snapshot references")
		}
		m.RequireVerification()
		return err
	}
	if s.Mode != External {
		_, warnings, err := listClaims(ctx, m.dr.BlobReader())
		if err != nil {
			return err
		}
		for _, id := range warnings {
			if !slices.Contains(s.warnings, id) {
				return ErrIndex
			}
		}
	}
	// A restore may have failed while we were walking the snapshots.
	// Only clear requests covered by this check.
	m.profileMu.Lock()
	if !m.recheck.CompareAndSwap(recheck, 0) {
		m.profileMu.Unlock()
		return ErrBusy
	}
	m.pendingWarning.Store(false)
	cleared := m.indexProblem.Swap(false)
	m.profileMu.Unlock()
	if cleared || recheck != 0 {
		m.persistCheck(ctx)
	}
	s.InvalidIndex = false
	s.quarantined = false
	return nil
}

// Verify lets a restore-only computer check a repaired vault without
// changing the maintenance owner, running GC or advancing either schedule.
// A Kopia-managed vault is only read, including when a check fails.
func (m *Manager) Verify(ctx context.Context) error {
	if m.local.ID == "" {
		return ErrProfile
	}
	if !m.tryLockIdle() {
		return ErrBusy
	}
	defer m.unlockOperation()
	ctx = freshListing(ctx)
	if err := m.checkStorage(ctx); err != nil {
		return err
	}
	if err := m.dr.Refresh(ctx); err != nil {
		return err
	}
	s, err := m.read(ctx, m.dr)
	if err != nil {
		return err
	}
	if s.Mode == External {
		return m.verifyReferences(ctx, s)
	}
	return m.exclusiveLocked(ctx, nil, func(ctx context.Context, current *state) error {
		if current.Mode == External {
			return ErrConflict
		}
		legacy := current.InvalidIndex
		if err := m.verifyReferences(ctx, current); err != nil {
			return err
		}
		if legacy {
			return repo.WriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceVerification"}, current.preference.save)
		}
		return nil
	})
}

func (m *Manager) Run(ctx context.Context, mode maintenance.Mode) error {
	if mode == maintenance.ModeAuto && !m.running.CompareAndSwap(false, true) {
		return ErrBusy
	}
	defer m.running.Store(false)

	err := m.exclusive(ctx, nil, func(ctx context.Context, s *state) error {
		transfer := !m.owns(s)
		if transfer {
			if mode != maintenance.ModeAuto {
				return ErrOwner
			}
			if s.InvalidIndex || s.quarantined || m.indexProblem.Load() {
				return ErrIndex
			}
			if !m.canTransfer(s) || !s.overdue(m.dr.Time()) {
				return nil
			}
		}
		if err := m.verify(ctx, s, mode == maintenance.ModeFull); err != nil {
			return err
		}
		if transfer {
			// A repeatedly failed owner may already have scheduled tomorrow's
			// retry. Do the overdue work on the verified successor now.
			if s.params.FullCycle.Enabled && !s.FullMissed.IsZero() {
				mode = maintenance.ModeFull
			} else if !s.params.FullCycle.Enabled && !s.QuickMissed.IsZero() {
				mode = maintenance.ModeQuick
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
	m.recordWriteResult(err)
	// A refused run has no result. In particular a shared warning can be
	// cleared by a successful check on another computer.
	m.failed.Store(err != nil && !errors.Is(err, ErrOwner) && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrIndex))
	return err
}

// A read-only status refresh is no evidence that the vault has free space.
// Back off scheduled writes but allow an explicit retry as soon as space is available.
func (m *Manager) recordWriteResult(err error) {
	m.clockSkew.Store(errors.Is(err, ErrClock))
	switch {
	case errors.Is(err, blob.ErrStorageFull):
		m.storageRetryAt.Store(m.dr.Time().Add(time.Hour).Unix())
	case err == nil:
		m.storageRetryAt.Store(0)
	}
}

func (s *state) resetFailures() {
	s.FullFailures, s.QuickFailures = 0, 0
	s.FullMissed, s.QuickMissed = time.Time{}, time.Time{}
}

func (s *state) report(ran maintenance.Mode, err error, now time.Time) {
	// With only optimization scheduled, a failed manual full run has
	// also deferred the due optimization. Don't lose its deadline.
	if ran == maintenance.ModeFull && err != nil && !s.params.FullCycle.Enabled &&
		s.params.QuickCycle.Enabled && !s.schedule.NextQuickMaintenanceTime.After(now) {
		ran = maintenance.ModeQuick
	}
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
		// A full cycle includes optimization. Keep its separate last-run
		// time, but don't let an earlier missed quick cycle cause a handoff.
		s.resetFailures()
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
	ctx = maintenance.TrackAttempts(ctx, s.FullMissed, s.QuickMissed)
	result := snapshotmaintenance.Result{Mode: maintenance.ModeNone}
	runErr := repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "vaultMaintenance"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		var err error
		result, err = snapshotmaintenance.RunWithResult(ctx, w, mode, snapshotmaintenance.Options{
			Safety: maintenance.SafetyFull, VerifyQuick: m.isCloud(),
		})
		return err
	})
	ran := result.Mode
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
	if ran == maintenance.ModeNone {
		// A preflight can fail after Kopia advanced its schedule but before
		// the callback runs. The schedule already records that attempt.
		// Never guess the mode or write a result after a failed index refresh.
		return runErr
	}
	if snapshotgc.IsMissingReference(runErr) {
		m.ReportMissingReference(ctx)
		// Avoid writing new manifests into a suspect index. The claim holder
		// will publish a small warning outside of it.
		return fmt.Errorf("%w: %w", ErrIndex, runErr)
	}
	if ran == maintenance.ModeFull {
		s.PlannedFull = result.ScheduledAt.Add(s.params.FullCycle.Interval)
	}
	s.PlannedQuick = result.ScheduledAt.Add(s.params.QuickCycle.Interval)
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
