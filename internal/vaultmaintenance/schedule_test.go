package vaultmaintenance

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/maintenance"
)

func TestInterruptedCycleKeepsItsOriginalDeadline(t *testing.T) {
	for _, mode := range []maintenance.Mode{maintenance.ModeFull, maintenance.ModeQuick} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			st := testStorage(t, vaultID)
			old := device(t, st, "retired")
			setup(t, old, true)
			if mode == maintenance.ModeQuick {
				require.NoError(t, old.Update(ctx, Change{Revision: status(t, old).Revision, Full: &Cycle{false, 86400}}))
			}
			overdue(t, old)
			// Stop after Kopia has advanced the schedule but before any
			// maintenance result could have been committed.
			err := repo.DirectWriteSession(ctx, old.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
				ctx = maintenance.TrackAttempts(ctx, time.Time{}, time.Time{})
				return maintenance.RunExclusive(ctx, w, maintenance.ModeAuto, false, func(_ context.Context, params maintenance.RunParameters) error {
					require.Equal(t, mode, params.Mode)
					return context.Canceled
				})
			})
			require.ErrorIs(t, err, context.Canceled)

			other := device(t, st, "new")
			after := status(t, other)
			require.True(t, after.NextQuick.After(other.dr.Time()))
			require.True(t, after.Failed)
			require.True(t, after.Overdue)
			require.True(t, after.LastQuick.IsZero())
			require.True(t, after.LastFull.IsZero())
			if mode == maintenance.ModeFull {
				require.True(t, after.NextFull.After(other.dr.Time()))
				// A later successful optimization must not erase the missed full.
				require.NoError(t, repo.DirectWriteSession(ctx, old.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
					s, err := maintenance.GetSchedule(ctx, w)
					if err != nil {
						return err
					}
					s.NextQuickMaintenanceTime = w.Time().Add(-time.Minute)
					return maintenance.SetSchedule(ctx, w, s)
				}))
				require.NoError(t, old.Run(ctx, maintenance.ModeAuto))
				after = status(t, other)
				require.False(t, after.LastQuick.IsZero())
				require.True(t, after.Failed)
				require.True(t, after.Overdue)
			}
			other.BackupSucceeded(ctx)
			next, err := other.Next(ctx)
			require.NoError(t, err)
			require.NotZero(t, next)
			require.True(t, next.Before(other.dr.Time()))
			// Every successor rechecks references, even on a local disk.
			base := other.dr
			other.dr = snapshotListing{base, func() error { return context.DeadlineExceeded }}
			require.ErrorIs(t, other.Run(ctx, maintenance.ModeAuto), context.DeadlineExceeded)
			require.True(t, status(t, old).ThisComputer)
			other.dr = base
			require.NoError(t, other.Run(ctx, maintenance.ModeAuto))
			after = status(t, other)
			require.True(t, after.ThisComputer)
			require.False(t, after.Failed)
			require.False(t, after.Overdue)
			if mode == maintenance.ModeFull {
				require.False(t, after.LastFull.IsZero())
			} else {
				require.False(t, after.LastQuick.IsZero())
				require.True(t, after.LastFull.IsZero())
			}
		})
	}
}

func TestOnlyManagedRetriesMayBeOverridden(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "retired")
	setup(t, old, true)
	state, err := old.read(ctx, old.dr)
	require.NoError(t, err)
	now := old.dr.Time()
	state.FullMissed = now.Add(-grace - time.Minute)
	state.FullFailures = 8
	state.LastQuick = now.Add(-time.Hour)
	state.PlannedFull = now.Add(12 * time.Hour)
	state.schedule.NextFullMaintenanceTime = state.PlannedFull
	save := func() {
		t.Helper()
		require.NoError(t, repo.DirectWriteSession(ctx, old.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
			if err := state.preference.save(ctx, w); err != nil {
				return err
			}
			return maintenance.SetSchedule(ctx, w, state.schedule)
		}))
	}
	save()
	next := device(t, st, "new")
	next.BackupSucceeded(ctx)
	require.True(t, status(t, next).Overdue)
	require.True(t, status(t, next).Attention)
	pause := now.Add(90 * time.Minute)
	state.schedule.NextFullMaintenanceTime = pause
	save()
	require.False(t, status(t, next).Overdue, "Kopia's explicit pause wins")
	start, err := next.Next(ctx)
	require.NoError(t, err)
	require.True(t, start.Equal(pause))
	require.NoError(t, next.Run(ctx, maintenance.ModeAuto))
	require.True(t, status(t, old).ThisComputer)
	state.schedule.NextFullMaintenanceTime = state.PlannedFull
	save()
	require.NoError(t, next.Run(ctx, maintenance.ModeAuto))
	after := status(t, next)
	require.True(t, after.ThisComputer)
	require.False(t, after.LastFull.IsZero())
	require.False(t, after.Failed)
}

func TestUncertainFilesystemRequiresConfirmation(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "retired")
	setup(t, old, true)
	overdue(t, old)
	next := New(device(t, st, "new").dr, vaultID, "INTERNAL_DRIVE")
	next.BackupSucceeded(ctx)
	require.NoError(t, next.Run(ctx, maintenance.ModeAuto))
	s := status(t, next)
	require.False(t, s.Coordinated)
	require.True(t, s.Attention)
	require.Equal(t, old.profile(), s.Owner)
	require.NoError(t, next.Update(ctx, Change{Mode: Automatic, DeviceID: next.local.ID, Revision: s.Revision, Confirm: true}))
	require.True(t, status(t, next).ThisComputer)
}

func TestRestoreOnlyComputerDoesNotPromptWhileAnotherCanTakeOver(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "retired")
	setup(t, old, true)
	overdue(t, old)
	require.False(t, status(t, old).Attention, "an overdue owner can run its own maintenance")
	restore := device(t, st, "borrowed")
	require.True(t, status(t, restore).Attention)
	candidate := device(t, st, "new")
	candidate.BackupSucceeded(ctx)
	require.NoError(t, candidate.Check(ctx))
	got := status(t, restore)
	require.False(t, got.Attention)
	require.True(t, got.Overdue)
	require.False(t, got.Eligible)
	require.NoError(t, restore.Run(ctx, maintenance.ModeAuto))
	require.True(t, status(t, old).ThisComputer)
}

func TestKopiaImportWithSameUserAndHostStillWaitsForHandoff(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, "kopia-repository-same-profile")
	kopia := device(t, st, "studio")
	setup(t, kopia, false)
	desktop := device(t, st, "studio")
	desktop.ImportReviewed(ctx)
	require.Empty(t, status(t, desktop).Issue)
	require.NoError(t, desktop.Update(ctx, Change{Mode: Automatic, Import: true, Confirm: true}))
	desktop.BackupSucceeded(ctx)
	s := status(t, desktop)
	require.False(t, s.Overdue)
	require.False(t, s.ThisComputer)
	require.ErrorIs(t, desktop.BeginManual(ctx), ErrOwner)
	next, err := desktop.Next(ctx)
	require.NoError(t, err)
	require.WithinDuration(t, desktop.dr.Time().Add(grace), next, time.Minute)
	require.NoError(t, desktop.Run(ctx, maintenance.ModeAuto))
	require.Empty(t, status(t, desktop).OwnerID)
	overdue(t, kopia)
	require.NoError(t, desktop.Run(ctx, maintenance.ModeAuto))
	require.True(t, status(t, desktop).ThisComputer)
	require.False(t, status(t, desktop).LastFull.IsZero())
}

func TestExistingKopiaProfileGetsOneLocalReviewPrompt(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, "kopia-repository-same-profile")
	desktop := device(t, st, "studio")
	setup(t, desktop, false)
	s := status(t, desktop)
	require.Equal(t, "reviewKopia", s.Issue)
	require.True(t, s.Attention)
	require.False(t, s.ThisComputer)
	desktop.ImportReviewed(ctx)
	reopened := New(desktop.dr, vaultID, "EXTERNAL_DRIVE")
	reopened.BackupSucceeded(ctx)
	s = status(t, reopened)
	require.Empty(t, s.Issue)
	require.False(t, s.Attention)
	require.Equal(t, External, s.Mode)
	entries, err := desktop.dr.FindManifests(ctx, preferenceLabels())
	require.NoError(t, err)
	require.Empty(t, entries)
	overdue(t, desktop)
	require.True(t, status(t, reopened).Attention, "the one-time hint never suppresses a genuinely overdue schedule")
}

type failingRefreshWriter struct {
	repo.DirectRepositoryWriter
}

func (w failingRefreshWriter) Refresh(context.Context) error { return context.DeadlineExceeded }

type failingRefreshRepo struct {
	repo.DirectRepository
}

func (r failingRefreshRepo) NewDirectWriter(ctx context.Context, opt repo.WriteSessionOptions) (context.Context, repo.DirectRepositoryWriter, error) {
	ctx, w, err := r.DirectRepository.NewDirectWriter(ctx, opt)
	if err != nil || opt.Purpose != "vaultMaintenance" {
		return ctx, w, err
	}
	return ctx, failingRefreshWriter{w}, nil
}

func setTestSchedule(t *testing.T, m *Manager, full, quick time.Time) {
	t.Helper()
	require.NoError(t, repo.DirectWriteSession(t.Context(), m.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		return maintenance.SetSchedule(ctx, w, &maintenance.Schedule{NextFullMaintenanceTime: full, NextQuickMaintenanceTime: quick})
	}))
}

func TestFailedRefreshCountsOnlyOnce(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	owner := device(t, st, "owner")
	setup(t, owner, true)
	owner.BackupSucceeded(ctx)
	now := owner.dr.Time()
	setTestSchedule(t, owner, now.Add(-time.Minute), now.Add(time.Hour))

	base := owner.dr
	owner.dr = failingRefreshRepo{base}
	err := owner.Run(ctx, maintenance.ModeAuto)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	owner.dr = base

	other := device(t, st, "other")
	s, err := other.read(ctx, other.dr)
	require.NoError(t, err)
	require.False(t, status(t, other).Attention)
	require.Equal(t, 1, s.FullFailures, "one failed attempt")
}

func TestInterruptedManualRetryPreservesMissedDeadline(t *testing.T) {
	t.Run("full", func(t *testing.T) { testInterruptedManualRetry(t, true) })
	t.Run("optimization only", func(t *testing.T) { testInterruptedManualRetry(t, false) })
}

func testInterruptedManualRetry(t *testing.T, fullEnabled bool) {
	t.Helper()
	ctx := t.Context()
	st := testStorage(t, vaultID)
	owner := device(t, st, "owner")
	setup(t, owner, true)
	if !fullEnabled {
		require.NoError(t, owner.Update(ctx, Change{Revision: status(t, owner).Revision, Full: &Cycle{false, 86400}}))
	}
	overdue(t, owner)

	interrupt := func(mode maintenance.Mode) {
		s, err := owner.read(ctx, owner.dr)
		require.NoError(t, err)
		err = repo.DirectWriteSession(ctx, owner.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
			ctx = maintenance.TrackAttempts(ctx, s.FullMissed, s.QuickMissed)
			return maintenance.RunExclusive(ctx, w, mode, false, func(context.Context, maintenance.RunParameters) error {
				return context.Canceled
			})
		})
		require.ErrorIs(t, err, context.Canceled)
	}
	interrupt(maintenance.ModeAuto)
	other := device(t, st, "other")
	first := status(t, other)
	require.True(t, first.Overdue)
	require.True(t, first.Failed)

	// User clicks "run now" (always ModeFull) before tomorrow's retry; the app
	// is closed during the long full cycle.
	interrupt(maintenance.ModeFull)
	second := status(t, other)
	require.True(t, second.Overdue, "the cycle missed a week ago is still missing")
}

func TestManualRunClearsMissedOptimization(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	owner := device(t, st, "owner")
	setup(t, owner, true)
	owner.BackupSucceeded(ctx)
	require.NoError(t, owner.Update(ctx, Change{Revision: status(t, owner).Revision, Full: &Cycle{false, 86400}}))

	// A failed full run also postpones the only scheduled cycle.
	s, err := owner.read(ctx, owner.dr)
	require.NoError(t, err)
	now := owner.dr.Time()
	s.schedule.NextQuickMaintenanceTime = now.Add(-grace - time.Hour)
	s.report(maintenance.ModeFull, context.DeadlineExceeded, now)
	require.Equal(t, 1, s.QuickFailures)
	require.Equal(t, s.schedule.NextQuickMaintenanceTime, s.QuickMissed)
	s.schedule.NextQuickMaintenanceTime = now.Add(-time.Minute)
	s.PlannedQuick = s.schedule.NextQuickMaintenanceTime
	require.NoError(t, repo.DirectWriteSession(ctx, owner.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		if err := s.preference.save(ctx, w); err != nil {
			return err
		}
		return maintenance.SetSchedule(ctx, w, s.schedule)
	}))
	require.True(t, status(t, owner).Overdue)

	require.NoError(t, owner.BeginManual(ctx))
	require.NoError(t, owner.Run(ctx, maintenance.ModeFull))
	after := status(t, owner)

	successor := device(t, st, "successor")
	successor.BackupSucceeded(ctx)
	require.NoError(t, successor.Run(ctx, maintenance.ModeAuto))
	require.False(t, after.Overdue)
	require.False(t, after.Failed)
	require.False(t, after.Attention)
	require.True(t, status(t, owner).ThisComputer)
}
