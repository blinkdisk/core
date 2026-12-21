package vaultmaintenance

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/maintenance"
)

const vaultID = "vlt_0123456789abcdef01234567"

func TestGraceAndFailures(t *testing.T) {
	now := time.Now()
	p := maintenance.DefaultParams()
	s := state{params: &p, schedule: &maintenance.Schedule{NextFullMaintenanceTime: now.Add(-grace).Add(time.Second), NextQuickMaintenanceTime: now.Add(-2 * grace)}}
	require.False(t, s.overdue(now), "an overdue optimization cannot override full maintenance")
	require.True(t, s.overdue(now.Add(time.Second)))
	s.schedule.NextFullMaintenanceTime = time.Time{}
	require.False(t, s.overdue(now), "unknown date is not a date in year one")
	s.Since = now.Add(-grace)
	require.True(t, s.overdue(now))
	s.schedule.NextFullMaintenanceTime = now.Add(grace)
	require.False(t, s.overdue(now), "respect an explicit pause")
	s.FullMissed = now.Add(-2 * grace)
	s.schedule.NextFullMaintenanceTime = now.Add(time.Hour)
	require.Equal(t, now.Add(time.Hour), s.deadline(), "wake at the end of the pause, without another week of delay")
	require.False(t, s.overdue(now), "even a short pause postpones a previously failed run")
	require.True(t, s.overdue(now.Add(time.Hour)))
	s.FullMissed = now.Add(-6 * 24 * time.Hour)
	require.Equal(t, now.Add(24*time.Hour), s.deadline(), "a retry date does not reset the grace period")
	s.FullMissed = time.Time{}
	p.FullCycle.Enabled = false
	require.True(t, s.overdue(now))
	p.QuickCycle.Enabled = false
	require.False(t, s.overdue(now))
	p = maintenance.DefaultParams()
	for i := range 10 {
		s.report(maintenance.ModeFull, errors.New("failed"), now)
		s.report(maintenance.ModeQuick, nil, now.Add(time.Hour))
		require.Equal(t, i+1, s.FullFailures)
	}
	require.True(t, s.repeatedFailure())
	require.True(t, s.LastFull.IsZero())
	require.False(t, s.LastQuick.IsZero())
	s.report(maintenance.ModeFull, nil, now.Add(24*time.Hour))
	require.False(t, s.repeatedFailure())
}

func TestVaultOrigin(t *testing.T) {
	require.True(t, nativeVault("vlt_abc", []byte("strg_abc")))
	require.True(t, nativeVault("vlt_abc", []byte("vlt_abc")))
	require.False(t, nativeVault("vlt_abc", []byte("strg_xyz")))
	require.False(t, nativeVault("vlt_abc", []byte("vlt_xyz")))
	require.False(t, nativeVault("vlt_abc", []byte{0, 255, 1, 2}))
	require.False(t, coordinatedStorage(blob.ConnectionInfo{Type: "webdav"}, "WEBDAV"))
	for _, provider := range []string{"INTERNAL_DRIVE", "NETWORK_DRIVE", ""} {
		require.False(t, coordinatedStorage(blob.ConnectionInfo{Type: "filesystem"}, provider))
	}
	require.True(t, coordinatedStorage(blob.ConnectionInfo{Type: "filesystem"}, "EXTERNAL_DRIVE"))
}

func testStorage(t *testing.T, id string) blob.Storage {
	t.Helper()
	ctx := t.Context()
	st, err := filesystem.New(ctx, &filesystem.Options{Path: t.TempDir()}, true)
	require.NoError(t, err)
	t.Cleanup(func() { st.Close(context.Background()) })
	require.NoError(t, repo.Initialize(ctx, st, &repo.NewRepositoryOptions{UniqueID: []byte(id)}, "password"))
	return st
}

func device(t *testing.T, st blob.Storage, host string) *Manager {
	t.Helper()
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "kopia.config")
	require.NoError(t, repo.Connect(ctx, file, st, "password", &repo.ConnectOptions{
		ClientOptions: repo.ClientOptions{Username: "alex", Hostname: host}, CachingOptions: content.CachingOptions{CacheDirectory: t.TempDir()},
	}))
	r, err := repo.Open(ctx, file, "password", &repo.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close(context.Background()) })
	return New(r.(repo.DirectRepository), vaultID, "EXTERNAL_DRIVE")
}

func setup(t *testing.T, m *Manager, managed bool) {
	t.Helper()
	p := maintenance.DefaultParams()
	p.Owner = m.profile()
	p.ListParallelism = 12
	require.NoError(t, repo.WriteSession(t.Context(), m.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		if err := maintenance.SetParams(ctx, w, &p); err != nil {
			return err
		}
		if managed {
			return m.Initialize(ctx, w)
		}
		return nil
	}))
}

func overdue(t *testing.T, m *Manager) {
	t.Helper()
	past := m.dr.Time().Add(-grace - time.Hour)
	require.NoError(t, repo.DirectWriteSession(t.Context(), m.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		return maintenance.SetSchedule(ctx, w, &maintenance.Schedule{NextFullMaintenanceTime: past, NextQuickMaintenanceTime: past})
	}))
}

func status(t *testing.T, m *Manager) *Status {
	t.Helper()
	require.NoError(t, m.dr.Refresh(t.Context()))
	s, err := m.Status(t.Context())
	require.NoError(t, err)
	return s
}

func TestTakeoverRequiresLocalBackupAndRespectsFixedChoice(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "old")
	setup(t, old, true)
	overdue(t, old)
	laptop := device(t, st, "laptop")
	require.False(t, status(t, laptop).Eligible)
	require.ErrorIs(t, laptop.BeginManual(ctx), ErrOwner)
	require.ErrorIs(t, laptop.Update(ctx, Change{Revision: status(t, laptop).Revision, Mode: Automatic, DeviceID: laptop.local.ID, Confirm: true}), ErrInvalid)
	require.NoError(t, laptop.Run(ctx, maintenance.ModeAuto))
	require.Equal(t, old.profile(), status(t, laptop).Owner)
	require.False(t, status(t, device(t, st, "old")).ThisComputer, "a reused hostname is a different installation")
	laptop.BackupSucceeded(ctx)
	require.True(t, status(t, New(laptop.dr, vaultID, "")).Eligible)
	next, err := laptop.Next(ctx)
	require.NoError(t, err)
	require.False(t, next.IsZero())
	require.True(t, next.Before(laptop.dr.Time()))
	require.NoError(t, laptop.Run(ctx, maintenance.ModeAuto))
	s := status(t, laptop)
	require.True(t, s.ThisComputer)
	require.Equal(t, laptop.profile(), s.Owner)
	require.False(t, s.LastFull.IsZero())
	require.Len(t, s.Devices, 2)
	require.False(t, s.Overdue)
	require.NoError(t, old.Run(ctx, maintenance.ModeAuto))
	require.Equal(t, laptop.profile(), status(t, old).Owner)
	require.ErrorIs(t, old.BeginManual(ctx), ErrOwner)

	require.ErrorIs(t, laptop.Update(ctx, Change{Revision: s.Revision, Mode: Manual, DeviceID: "unregistered", Confirm: true}), ErrInvalid)
	require.ErrorIs(t, laptop.Update(ctx, Change{Revision: s.Revision, Mode: Manual, DeviceID: old.local.ID}), ErrConfirm)
	require.NoError(t, laptop.Update(ctx, Change{Revision: s.Revision, Mode: Manual, DeviceID: old.local.ID, Confirm: true}))
	require.ErrorIs(t, laptop.Update(ctx, Change{Revision: s.Revision, Mode: Automatic}), ErrConflict)
	overdue(t, laptop)
	require.NoError(t, laptop.Run(ctx, maintenance.ModeAuto))
	fixed := status(t, laptop)
	require.True(t, fixed.Attention)
	require.Equal(t, Manual, fixed.Mode)
	require.Equal(t, old.profile(), fixed.Owner)
	require.True(t, status(t, old).ThisComputer)
	require.NoError(t, old.BeginManual(ctx))
	require.ErrorIs(t, old.BeginManual(ctx), ErrBusy)
	require.NoError(t, old.Run(ctx, maintenance.ModeFull))
	require.False(t, status(t, old).Running)

	p, err := maintenance.GetParams(ctx, old.dr)
	require.NoError(t, err)
	require.Equal(t, 12, p.ListParallelism)
	require.Equal(t, old.profile(), p.Owner)
}

func TestUnmanagedImportAndMigratedVault(t *testing.T) {
	ctx := t.Context()
	for _, id := range []string{"strg_0123456789abcdef01234567", vaultID, "imported-repo-uuid-123456"} {
		t.Run(id, func(t *testing.T) {
			st := testStorage(t, id)
			old := device(t, st, "old")
			setup(t, old, false)
			other := device(t, st, "old")
			next, err := other.Next(ctx)
			require.NoError(t, err)
			require.True(t, next.IsZero())
			require.False(t, status(t, other).ThisComputer)
			laptop := device(t, st, "laptop")
			overdue(t, laptop)
			laptop.BackupSucceeded(ctx)
			require.NoError(t, laptop.Run(ctx, maintenance.ModeAuto))
			s := status(t, laptop)
			require.Equal(t, old.profile(), s.Owner)
			require.True(t, s.Attention)
			if !laptop.native {
				require.Equal(t, External, s.Mode)
				require.ErrorIs(t, laptop.Update(ctx, Change{Revision: s.Revision, Mode: Automatic}), ErrConfirm)
				require.NoError(t, laptop.Update(ctx, Change{Import: true, Mode: Automatic, Confirm: true}))
				require.NoError(t, laptop.Run(ctx, maintenance.ModeAuto))
			} else {
				require.True(t, s.Legacy)
				require.False(t, s.Coordinated)
				require.NoError(t, laptop.Update(ctx, Change{Revision: s.Revision, Mode: Automatic, DeviceID: laptop.local.ID, Confirm: true}))
			}
			require.True(t, status(t, laptop).ThisComputer)
			require.NoError(t, repo.WriteSession(ctx, laptop.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
				p := maintenance.DefaultParams()
				p.Owner = "backup@server"
				return maintenance.SetParams(ctx, w, &p)
			}))
			require.Equal(t, External, status(t, laptop).Mode, "respect new Kopia ownership")
			require.NoError(t, laptop.Update(ctx, Change{Import: true, Mode: Automatic, Confirm: true}))
			require.Equal(t, External, status(t, laptop).Mode)
		})
	}
}

func TestClaimPreventsConcurrentAndStaleHandoffs(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	b := device(t, st, "b")
	s := status(t, b)
	change := Change{Revision: s.Revision, Mode: Manual, DeviceID: b.local.ID, Confirm: true}
	require.NoError(t, a.exclusive(ctx, nil, func(ctx context.Context, _ *state) error {
		require.ErrorIs(t, b.Update(ctx, change), ErrBusy)
		require.True(t, status(t, b).Busy)
		return nil
	}))
	id := claimPrefix + blob.ID(uuid.NewString())
	require.NoError(t, st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}))
	change.Recover = "made-up-token"
	require.ErrorIs(t, b.Update(ctx, change), ErrConflict)
	require.Empty(t, status(t, b).Recover)
	claims, err := blob.ListAllBlobs(ctx, st, claimPrefix)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, id, claims[0].BlobID)
	require.NotEmpty(t, recoveryToken(claims, a.dr.Time().Add(25*time.Hour)))
	require.NoError(t, st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{SetModTime: a.dr.Time().Add(-25 * time.Hour)}))
	change.Recover = status(t, b).Recover
	require.NotEmpty(t, change.Recover)
	change.Revision = "stale"
	require.ErrorIs(t, b.Update(ctx, change), ErrConflict)
	require.Equal(t, change.Recover, status(t, b).Recover)
	change.Revision = s.Revision
	require.NoError(t, st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}))
	require.ErrorIs(t, b.Update(ctx, change), ErrConflict, "a renewed claim cannot be removed")
	require.True(t, status(t, b).Busy)
	require.NoError(t, st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{SetModTime: a.dr.Time().Add(-26 * time.Hour)}))
	change.Recover = status(t, b).Recover
	require.NoError(t, b.Update(ctx, change))
	require.False(t, status(t, b).Busy)
	require.True(t, status(t, b).ThisComputer)
}

func TestTwoEligibleComputersCannotBothTakeOver(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "old")
	setup(t, old, true)
	overdue(t, old)
	a, b := device(t, st, "laptop"), device(t, st, "desktop")
	for _, m := range []*Manager{a, b} {
		m.BackupSucceeded(ctx)
		require.True(t, status(t, m).Overdue)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, m := range []*Manager{a, b} {
		go func() {
			<-start
			results <- m.Run(ctx, maintenance.ModeAuto)
		}()
	}
	close(start)
	for range 2 {
		err := <-results
		if err != nil {
			require.ErrorIs(t, err, ErrBusy)
		}
	}
	// Both may back off. The next uncontested check must converge to a
	// single owner without a second run from the other installation.
	for _, m := range []*Manager{a, b} {
		require.NoError(t, m.Run(ctx, maintenance.ModeAuto))
	}
	sa, sb := status(t, a), status(t, b)
	require.Equal(t, sa.Owner, sb.Owner)
	require.NotEqual(t, sa.ThisComputer, sb.ThisComputer)
	require.False(t, sa.LastFull.IsZero())
	require.Equal(t, sa.LastFull, sb.LastFull)
	require.False(t, sa.Busy)
	require.False(t, sb.Busy)
	history, err := maintenance.GetSchedule(ctx, a.dr)
	require.NoError(t, err)
	require.Len(t, history.Runs[maintenance.TaskSnapshotGarbageCollection], 1)
}

func TestChangingImportedSchedulesPreservesPauseAndUnusualIntervals(t *testing.T) {
	now := time.Now()
	paused := now.Add(8 * 24 * time.Hour)
	next := paused
	var planned time.Time
	p := maintenance.CycleParams{Enabled: true, Interval: 15 * time.Second}
	require.NoError(t, updateCycle(&p, &next, &planned, &Cycle{false, 15}, now))
	require.False(t, p.Enabled)
	require.NoError(t, updateCycle(&p, &next, &planned, &Cycle{true, 15}, now))
	require.Equal(t, 15*time.Second, p.Interval)
	require.NoError(t, updateCycle(&p, &next, &planned, &Cycle{true, 7200}, now))
	require.Equal(t, paused, next)
	require.ErrorIs(t, updateCycle(&p, &next, &planned, &Cycle{true, 15}, now), ErrInvalid)
}

func TestCycleChangeAndFallback(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	s := status(t, a)
	require.ErrorIs(t, a.Update(ctx, Change{Revision: s.Revision, Full: &Cycle{true, 0}}), ErrInvalid)
	require.NoError(t, a.Update(ctx, Change{Revision: s.Revision, Full: &Cycle{false, 86400}, Quick: &Cycle{true, 1800}}))
	s = status(t, a)
	require.False(t, s.Full.Enabled)
	require.Equal(t, int64(1800), s.Quick.Seconds)
	require.WithinDuration(t, a.dr.Time().Add(30*time.Minute), s.NextQuick, time.Minute)
	b := device(t, st, "b")
	b.BackupSucceeded(ctx)
	overdue(t, b)
	require.NoError(t, b.Run(ctx, maintenance.ModeAuto))
	s = status(t, b)
	require.True(t, s.ThisComputer)
	require.True(t, s.LastFull.IsZero())
	require.False(t, s.LastQuick.IsZero())
	require.NoError(t, b.Update(ctx, Change{Revision: s.Revision, Quick: &Cycle{false, 1800}}))
	overdue(t, b)
	s = status(t, b)
	require.False(t, s.Overdue)
	require.False(t, s.Attention)
	next, err := b.Next(ctx)
	require.NoError(t, err)
	require.True(t, next.IsZero())
}

func TestShorteningIntervalsRespectsKopiaPause(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	require.NoError(t, a.Run(ctx, maintenance.ModeAuto))
	s := status(t, a)
	require.False(t, s.LastFull.IsZero())
	// A Kopia pause can end sooner than the original 24-hour interval.
	pause := a.dr.Time().Add(6 * time.Hour)
	require.NoError(t, repo.DirectWriteSession(ctx, a.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		schedule, err := maintenance.GetSchedule(ctx, w)
		if err != nil {
			return err
		}
		schedule.NextFullMaintenanceTime = pause
		return maintenance.SetSchedule(ctx, w, schedule)
	}))
	require.NoError(t, a.Update(ctx, Change{Revision: s.Revision, Full: &Cycle{true, 3600}, Quick: &Cycle{true, 1800}}))
	after := status(t, a)
	require.True(t, pause.Equal(after.NextFull))
	require.True(t, after.NextQuick.Equal(s.NextQuick.Add(-30*time.Minute)))
	require.NoError(t, a.Update(ctx, Change{Revision: after.Revision, Quick: &Cycle{true, 900}}))
	require.True(t, status(t, a).NextQuick.Equal(s.NextQuick.Add(-45*time.Minute)))
}

func TestShorteningIntervalCannotBackdateTakeover(t *testing.T) {
	now := time.Now()
	p := maintenance.CycleParams{Enabled: true, Interval: 30 * 24 * time.Hour}
	next := now.Add(24 * time.Hour)
	planned := next
	require.NoError(t, updateCycle(&p, &next, &planned, &Cycle{true, 3600}, now))
	require.Equal(t, now, next)
	require.Equal(t, next, planned)
}

func TestManualRunReservesLocalManager(t *testing.T) {
	ctx := t.Context()
	m := device(t, testStorage(t, vaultID), "owner")
	setup(t, m, true)
	s := status(t, m)

	m.op.Lock() // repository refresh in progress
	err := m.BeginManual(ctx)
	m.op.Unlock()
	require.ErrorIs(t, err, ErrBusy)

	change := Change{Revision: s.Revision, Full: &Cycle{false, 86400}}
	require.NoError(t, m.BeginManual(ctx))
	require.ErrorIs(t, m.Update(ctx, change), ErrBusy)
	m.CancelManual()
	require.NoError(t, m.Update(ctx, change))
	require.NoError(t, m.BeginManual(ctx))
	require.NoError(t, m.Run(ctx, maintenance.ModeFull))
	require.False(t, status(t, m).LastFull.IsZero())
}
