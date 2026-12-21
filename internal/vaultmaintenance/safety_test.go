package vaultmaintenance

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/beforeop"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotgc"
)

type fullStorageRepo struct{ repo.DirectRepository }

type fullStorageWriter struct{ repo.DirectRepositoryWriter }

func (r fullStorageRepo) NewDirectWriter(ctx context.Context, opt repo.WriteSessionOptions) (context.Context, repo.DirectRepositoryWriter, error) {
	ctx, w, err := r.DirectRepository.NewDirectWriter(ctx, opt)
	if err != nil {
		return ctx, w, err
	}
	return ctx, fullStorageWriter{w}, nil
}

func (w fullStorageWriter) BlobStorage() blob.Storage {
	return beforeop.NewWrapper(w.DirectRepositoryWriter.BlobStorage(), nil, nil, nil,
		func(context.Context, blob.ID, *blob.PutOptions) error { return blob.ErrStorageFull })
}

func TestFullStorageSurvivesRefreshAndAllowsRetry(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "previous")
	setup(t, old, true)
	overdue(t, old)
	m := device(t, st, "new")
	m.BackupSucceeded(ctx)
	require.NoError(t, m.Check(ctx))
	base := m.dr
	m.dr = fullStorageRepo{base}
	change := Change{Revision: status(t, m).Revision, Mode: Automatic, DeviceID: m.local.ID, Confirm: true}
	require.ErrorIs(t, m.Update(ctx, change), blob.ErrStorageFull)
	require.NoError(t, m.Refresh(ctx))
	require.NoError(t, m.Check(ctx))
	s := status(t, m)
	require.Equal(t, "storageFull", s.Issue)
	require.True(t, s.Attention)
	require.Equal(t, old.profile(), s.Owner)
	next, err := m.Next(ctx)
	require.NoError(t, err)
	require.WithinDuration(t, m.dr.Time().Add(time.Hour), next, time.Minute)

	m.dr = base
	require.NoError(t, m.Update(ctx, change))
	require.Empty(t, status(t, m).Issue)
	require.True(t, status(t, m).ThisComputer)
}

func TestUnreadableProfileNeverReplacesOwner(t *testing.T) {
	ctx := t.Context()
	m := device(t, testStorage(t, vaultID), "owner")
	setup(t, m, true)
	contents, err := os.ReadFile(m.file)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(m.file, []byte("broken"), 0o600))
	bad := New(m.dr, vaultID, "")
	bad.BackupSucceeded(ctx)
	bad.RequireVerification()
	require.ErrorIs(t, bad.Check(ctx), ErrProfile)
	require.ErrorIs(t, bad.BeginManual(ctx), ErrProfile)
	require.ErrorIs(t, bad.Run(ctx, maintenance.ModeAuto), ErrProfile)
	require.Equal(t, "profile", status(t, bad).Issue)
	next, err := bad.Next(ctx)
	require.NoError(t, err)
	require.True(t, next.IsZero())
	untouched, err := os.ReadFile(m.file)
	require.NoError(t, err)
	require.Equal(t, "broken", string(untouched))
	require.NoError(t, os.WriteFile(m.file, contents, 0o600))
	require.True(t, status(t, New(m.dr, vaultID, "")).ThisComputer)
}

func TestInterruptedClaimIsOnlyRemovedByTheOriginalInstallation(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	overdue(t, a)
	b := device(t, st, "a") // same name, separate installation
	b.BackupSucceeded(ctx)
	live := New(a.dr, vaultID, "")
	require.NoError(t, a.exclusive(ctx, nil, func(ctx context.Context, _ *state) error {
		require.ErrorIs(t, live.Check(ctx), ErrBusy)
		require.True(t, status(t, b).Busy)
		return nil
	}))

	// Simulate a process killed between publishing and releasing its claim.
	suffix := uuid.NewString()
	require.NoError(t, os.WriteFile(a.file+".claim", []byte(suffix), 0o600))
	require.NoError(t, st.PutBlob(ctx, claimPrefix+blob.ID(suffix), gather.FromSlice([]byte{1}), blob.PutOptions{}))
	require.NoError(t, b.Check(ctx))
	require.ErrorIs(t, b.Run(ctx, maintenance.ModeAuto), ErrBusy)
	require.True(t, status(t, b).Busy)
	next, err := b.Next(ctx)
	require.NoError(t, err)
	require.True(t, next.After(time.Now().Add(4*time.Minute)))
	restarted := New(a.dr, vaultID, "")
	require.NoError(t, restarted.Check(ctx))
	require.False(t, status(t, b).Busy)
	require.NoFileExists(t, a.file+".claim")
	require.NotZero(t, restarted.recheck.Load())
	require.NoError(t, restarted.Run(ctx, maintenance.ModeAuto))
	require.False(t, status(t, restarted).LastFull.IsZero())
}

func TestUnknownBlobAndDamagedClaimJournal(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	unknown := claimPrefix + "future-marker"
	require.NoError(t, st.PutBlob(ctx, unknown, gather.FromSlice([]byte{1}), blob.PutOptions{}))
	require.False(t, status(t, a).Busy)
	require.Empty(t, status(t, a).Issue)
	id := claimPrefix + blob.ID(uuid.NewString())
	require.NoError(t, st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}))
	require.NoError(t, os.WriteFile(a.file+".claim", []byte("../damaged"), 0o600))
	require.NoError(t, a.Check(ctx))
	require.NotZero(t, a.recheck.Load())
	require.NoFileExists(t, a.file+".claim")
	require.ErrorIs(t, a.Run(ctx, maintenance.ModeAuto), ErrBusy)
	require.True(t, status(t, a).Busy)
	_, err := st.GetMetadata(ctx, id)
	require.NoError(t, err, "never delete a remote claim on the basis of corrupt local data")
	require.NoError(t, st.DeleteBlob(ctx, id))
	require.NoError(t, a.Run(ctx, maintenance.ModeAuto))
	_, err = st.GetMetadata(ctx, unknown)
	require.NoError(t, err, "leave unrelated objects untouched")
}

func TestRestoreOnlyDeviceSharesMissingReferencesAfterRestart(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "owner")
	setup(t, a, true)
	quickDue(t, a)
	b := device(t, st, "borrowed")
	b.RequireVerification() // e.g. destination full, not a confirmed missing reference
	require.NoError(t, b.Check(ctx))
	require.Empty(t, status(t, a).Issue)
	b.ReportMissingReference(ctx)
	restarted := New(b.dr, vaultID, "EXTERNAL_DRIVE")
	require.True(t, restarted.pendingWarning.Load())
	require.NoError(t, restarted.Check(ctx))
	require.False(t, restarted.pendingWarning.Load())
	require.False(t, status(t, b).Eligible)
	require.Equal(t, "index", status(t, a).Issue)
	require.ErrorIs(t, a.Run(ctx, maintenance.ModeAuto), ErrIndex)
	require.True(t, status(t, a).LastQuick.IsZero())
	require.NoError(t, a.BeginManual(ctx))
	require.NoError(t, a.Run(ctx, maintenance.ModeFull))
	require.Empty(t, status(t, a).Issue)
	reopened := New(b.dr, vaultID, "EXTERNAL_DRIVE")
	require.NoError(t, reopened.Check(ctx))
	require.Empty(t, status(t, a).Issue, "do not re-publish an acknowledged report")
	require.Empty(t, status(t, reopened).Issue, "the other computer already completed verification")
	require.False(t, status(t, reopened).ThisComputer)
}

func TestUnpluggedDriveDoesNotPublishMissingData(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	owner := device(t, st, "owner")
	setup(t, owner, true)
	var oid object.ID
	require.NoError(t, repo.WriteSession(ctx, owner.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		ow := w.NewObjectWriter(ctx, object.WriterOptions{})
		defer ow.Close()
		if _, err := ow.Write([]byte("recoverable after reconnect")); err != nil {
			return err
		}
		var err error
		oid, err = ow.Result()
		return err
	}))
	restorer := device(t, st, "borrowed")
	path := st.ConnectionInfo().Config.(*filesystem.Options).Path
	require.NoError(t, os.Rename(path, path+".offline"))
	t.Cleanup(func() { _ = os.Rename(path+".offline", path) })
	r, err := restorer.dr.OpenObject(ctx, oid)
	if err == nil {
		_, err = io.Copy(io.Discard, r)
		r.Close()
	}
	require.True(t, snapshotgc.IsMissingReference(err), "the file provider reports the missing drive as a missing pack")
	restorer.ReportMissingReference(ctx)
	require.NoError(t, os.Rename(path+".offline", path))
	require.NoError(t, restorer.Check(ctx))
	require.Empty(t, status(t, owner).Issue, "the owner should not be blocked by another computer losing its mount")
	require.NotZero(t, restorer.recheck.Load())
	require.NoError(t, owner.Run(ctx, maintenance.ModeAuto))
}

func TestUnpluggingDuringReleasePreservesClaimJournal(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "owner")
	setup(t, a, true)
	path := st.ConnectionInfo().Config.(*filesystem.Options).Path
	t.Cleanup(func() { _ = os.Rename(path+".offline", path) })
	require.NoError(t, a.exclusive(ctx, nil, func(_ context.Context, _ *state) error {
		return os.Rename(path, path+".offline")
	}))
	require.FileExists(t, a.file+".claim")
	require.NoError(t, os.Rename(path+".offline", path))
	require.True(t, status(t, a).Busy)
	require.NoError(t, a.Check(ctx))
	require.NoFileExists(t, a.file+".claim")
	require.False(t, status(t, a).Busy)
}

func TestDifferentDriveAtSamePathRejectsMaintenance(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "owner")
	setup(t, a, true)
	a.ReportMissingReference(ctx)
	other := testStorage(t, "a-different-vault")
	path := st.ConnectionInfo().Config.(*filesystem.Options).Path
	replacement := other.ConnectionInfo().Config.(*filesystem.Options).Path
	require.NoError(t, os.Rename(path, path+".offline"))
	t.Cleanup(func() { _ = os.Rename(path+".offline", path) })
	require.NoError(t, os.Rename(replacement, path))
	t.Cleanup(func() { _ = os.Rename(path, replacement) })

	before, err := blob.ReadBlobMap(ctx, st)
	require.NoError(t, err)
	require.ErrorIs(t, a.Check(ctx), repo.ErrRepositoryIDMismatch)
	require.ErrorIs(t, a.Verify(ctx), repo.ErrRepositoryIDMismatch)
	require.ErrorIs(t, a.Run(ctx, maintenance.ModeAuto), repo.ErrRepositoryIDMismatch)
	require.True(t, a.pendingWarning.Load())
	after, err := blob.ReadBlobMap(ctx, st)
	require.NoError(t, err)
	require.Equal(t, before, after, "never write warnings or claims into the replacement vault")
}

func TestNewWarningSurvivesEarlierVerification(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "owner")
	setup(t, a, true)
	quickDue(t, a)
	b := device(t, st, "borrowed")
	b.ReportMissingReference(ctx)
	require.NoError(t, b.Check(ctx))
	s := status(t, a)
	require.Equal(t, "index", s.Issue)
	require.ErrorIs(t, a.Update(ctx, Change{Revision: s.Revision, Quick: &Cycle{false, 3600}}), ErrIndex)
	report := func() {
		b.ReportMissingReference(ctx)
		require.NoError(t, b.Check(ctx))
	}
	// Report once during verification and once after a successful check
	// but before the old warnings would have been cleared.
	base := a.dr
	a.dr = snapshotListing{base, func() error { report(); return nil }}
	require.ErrorIs(t, a.Verify(ctx), ErrIndex)
	a.dr = base
	require.NoError(t, a.exclusive(ctx, nil, func(ctx context.Context, state *state) error {
		require.NoError(t, a.verifyReferences(ctx, state))
		report()
		return nil
	}))
	require.Equal(t, "index", status(t, a).Issue)
	require.ErrorIs(t, a.Run(ctx, maintenance.ModeAuto), ErrIndex)
	require.NoError(t, b.Verify(ctx))
	after := status(t, a)
	require.Empty(t, after.Issue)
	require.False(t, after.Failed, "a blocked run isn't a failed cycle after the other computer verified the repair")
	require.True(t, after.ThisComputer)
	require.True(t, after.NextQuick.Equal(s.NextQuick))
	require.True(t, after.LastQuick.IsZero())
	require.False(t, status(t, b).Eligible)
	require.False(t, status(t, b).ThisComputer)
}

func TestExternalVerificationDoesNotWriteToKopiaStorage(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, "external-kopia-repository")
	m := device(t, st, "studio")
	setup(t, m, false)
	m.ImportReviewed(ctx)
	before, err := blob.ReadBlobMap(ctx, st)
	require.NoError(t, err)
	m.ReportMissingReference(ctx)
	require.NoError(t, m.Check(ctx))
	require.Equal(t, "index", status(t, m).Issue)
	m.dr = fullStorageRepo{m.dr}
	require.NoError(t, m.Verify(ctx))
	s := status(t, m)
	require.False(t, s.Eligible)
	require.Empty(t, s.Issue)
	require.Equal(t, External, s.Mode)
	after, err := blob.ReadBlobMap(ctx, st)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func addBrokenSnapshot(t *testing.T, m *Manager) manifest.ID {
	t.Helper()
	ctx := t.Context()
	id, err := object.ParseID("k65123456789012345678901234567890")
	require.NoError(t, err)
	stamp := fs.UTCTimestampFromTime(m.dr.Time())
	var mid manifest.ID
	require.NoError(t, repo.WriteSession(ctx, m.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		mid, err = snapshot.SaveSnapshot(ctx, w, &snapshot.Manifest{
			Source:    snapshot.SourceInfo{Host: "other", UserName: "alex", Path: "/testdata"},
			StartTime: stamp, EndTime: stamp,
			RootEntry: &snapshot.DirEntry{Name: "testdata", Type: snapshot.EntryTypeDirectory, ObjectID: id, DirSummary: &fs.DirectorySummary{}},
		})
		return err
	}))
	return mid
}

func quickDue(t *testing.T, m *Manager) {
	t.Helper()
	require.NoError(t, repo.DirectWriteSession(t.Context(), m.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		schedule, err := maintenance.GetSchedule(ctx, w)
		if err != nil {
			return err
		}
		schedule.NextFullMaintenanceTime = w.Time().Add(24 * time.Hour)
		schedule.NextQuickMaintenanceTime = w.Time().Add(-time.Minute)
		return maintenance.SetSchedule(ctx, w, schedule)
	}))
}

func TestIndexWarningBlocksQuickOnAnotherComputer(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	missing := addBrokenSnapshot(t, a)
	quickDue(t, a)
	b := device(t, st, "b")
	b.RequireVerification()
	confirm := Change{Revision: status(t, b).Revision, Mode: Manual, DeviceID: b.local.ID, Confirm: true}
	require.ErrorIs(t, b.Update(ctx, confirm), ErrIndex)
	s := status(t, a)
	require.Equal(t, "index", s.Issue)
	require.True(t, s.Attention)
	require.False(t, s.Busy)
	next, err := a.Next(ctx)
	require.NoError(t, err)
	require.True(t, next.IsZero())
	require.ErrorIs(t, a.Run(ctx, maintenance.ModeAuto), ErrIndex)
	require.True(t, status(t, a).LastQuick.IsZero())
	require.ErrorIs(t, b.Update(ctx, confirm), ErrIndex)
	require.True(t, status(t, a).ThisComputer)

	// Remove only the artificial broken snapshot to simulate external repair.
	require.NoError(t, repo.WriteSession(ctx, a.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return w.DeleteManifest(ctx, missing)
	}))
	require.ErrorIs(t, a.Run(ctx, maintenance.ModeAuto), ErrIndex)
	require.NoError(t, b.Update(ctx, confirm))
	require.Empty(t, status(t, a).Issue)
	require.Equal(t, b.local.ID, status(t, a).OwnerID)
}

func TestMissingReferencedPackStopsHandoff(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "old")
	setup(t, old, true)
	overdue(t, old)
	next := device(t, st, "new")
	next.BackupSucceeded(ctx)
	next.dr = snapshotListing{next.dr, func() error { return blob.ErrBlobNotFound }}
	require.ErrorIs(t, next.Run(ctx, maintenance.ModeAuto), ErrIndex)
	s := status(t, old)
	require.True(t, s.ThisComputer)
	require.Equal(t, "index", s.Issue)
	require.ErrorIs(t, old.Run(ctx, maintenance.ModeAuto), ErrIndex)
}

func TestRecheckRequiresReferencedPackEvenWithIntactIndex(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	owner := device(t, st, "previous")
	setup(t, owner, true)
	var oid object.ID
	require.NoError(t, repo.WriteSession(ctx, owner.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		payload := []byte("test data in a referenced pack")
		obj := w.NewObjectWriter(ctx, object.WriterOptions{})
		defer obj.Close()
		_, err := obj.Write(payload)
		require.NoError(t, err)
		oid, err = obj.Result()
		require.NoError(t, err)
		stamp := fs.UTCTimestampFromTime(w.Time())
		_, err = snapshot.SaveSnapshot(ctx, w, &snapshot.Manifest{
			Source:    snapshot.SourceInfo{Host: "previous", UserName: "alex", Path: "/file"},
			StartTime: stamp, EndTime: stamp,
			RootEntry: &snapshot.DirEntry{Name: "file", Type: snapshot.EntryTypeFile, FileSize: int64(len(payload)), ObjectID: oid, ModTime: stamp},
		})
		return err
	}))
	ids, err := owner.dr.VerifyObject(ctx, oid)
	require.NoError(t, err)
	require.Len(t, ids, 1)
	info, err := owner.dr.ContentInfo(ctx, ids[0])
	require.NoError(t, err)
	var pack gather.WriteBuffer
	defer pack.Close()
	require.NoError(t, st.GetBlob(ctx, info.PackBlobID, 0, -1, &pack))
	require.NoError(t, st.DeleteBlob(ctx, info.PackBlobID))
	next := device(t, st, "new")
	_, err = next.dr.VerifyObject(ctx, oid)
	require.NoError(t, err, "the content index still has the missing pack's entry")
	next.ReportMissingReference(ctx)
	require.NoError(t, next.Check(ctx))
	confirm := Change{Revision: status(t, next).Revision, Mode: Manual, DeviceID: next.local.ID, Confirm: true}
	require.ErrorIs(t, next.Update(ctx, confirm), ErrIndex)
	require.True(t, status(t, owner).ThisComputer)
	require.NoError(t, owner.BeginManual(ctx))
	require.ErrorIs(t, owner.Run(ctx, maintenance.ModeFull), ErrIndex)
	require.True(t, status(t, owner).LastFull.IsZero())
	require.NoError(t, st.PutBlob(ctx, info.PackBlobID, pack.Bytes(), blob.PutOptions{}))
	require.NoError(t, next.Update(ctx, confirm))
	require.True(t, status(t, next).ThisComputer)
	require.Empty(t, status(t, next).Issue)
}

// Exercise the CloudBlink policy against a local test repository.
type cloudReader struct{ blob.Reader }

func (cloudReader) ConnectionInfo() blob.ConnectionInfo { return blob.ConnectionInfo{Type: "bdc"} }

type cloudRepo struct{ repo.DirectRepository }

func (r cloudRepo) BlobReader() blob.Reader { return cloudReader{r.DirectRepository.BlobReader()} }

func TestCloudQuickChecksNewSnapshotsAfterSuccessfulFull(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	a.dr = cloudRepo{a.dr}
	require.NoError(t, a.Run(ctx, maintenance.ModeAuto))
	before := status(t, a)
	require.False(t, before.LastFull.IsZero())
	b := device(t, st, "b")
	addBrokenSnapshot(t, b)
	quickDue(t, b)
	require.ErrorIs(t, a.Run(ctx, maintenance.ModeAuto), ErrIndex)
	after := status(t, a)
	require.Equal(t, "index", after.Issue)
	require.True(t, after.LastQuick.IsZero())
	require.Equal(t, before.LastFull, after.LastFull)
}

func TestClaimLostWhileAsleepRevokesStorageWrites(t *testing.T) {
	ctx := t.Context()
	m := device(t, testStorage(t, vaultID), "laptop")
	now := time.Now()
	h := &heartbeat{now: func() time.Time { return now }}
	h.last.Store(now.UnixNano())
	guarded := beforeop.WithWriteGuard(ctx, h.check)
	require.NoError(t, repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		st := w.BlobStorage()
		id := claimPrefix + blob.ID(uuid.NewString())
		data := gather.FromSlice([]byte{1})
		require.NoError(t, st.PutBlob(guarded, id, data, blob.PutOptions{}))
		now = now.Add(renewalInterval)
		require.NoError(t, h.renew(guarded, st, id))
		require.Zero(t, h.age())
		now = now.Add(recoveryDelay + time.Hour)
		require.NoError(t, st.DeleteBlob(ctx, id))
		require.ErrorIs(t, h.renew(guarded, st, id), ErrBusy)
		_, err := st.GetMetadata(ctx, id)
		require.ErrorIs(t, err, blob.ErrBlobNotFound)
		require.ErrorIs(t, st.PutBlob(guarded, "stale-write", data, blob.PutOptions{}), ErrBusy)
		require.NoError(t, st.PutBlob(ctx, "live-backup", data, blob.PutOptions{}))
		require.ErrorIs(t, st.DeleteBlob(guarded, "live-backup"), ErrBusy)
		_, err = st.GetMetadata(ctx, "live-backup")
		return err
	}))
}

func TestClaimRenewalStopsIfAnotherClaimAppears(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	id := claimPrefix + blob.ID(uuid.NewString())
	now := time.Now()
	h := &heartbeat{now: func() time.Time { return now }}
	h.last.Store(now.Add(-renewalInterval).UnixNano())
	require.ErrorIs(t, h.renew(ctx, st, id), blob.ErrBlobNotFound)
	for _, marker := range []blob.ID{id, claimPrefix + blob.ID(uuid.NewString())} {
		require.NoError(t, st.PutBlob(ctx, marker, gather.FromSlice([]byte{1}), blob.PutOptions{}))
	}
	require.ErrorIs(t, h.renew(ctx, st, id), ErrBusy)
}

func TestOnlyConfirmedRepairCanResolveConflictingSettings(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	a := device(t, st, "a")
	setup(t, a, true)
	b := device(t, st, "b")
	b.BackupSucceeded(ctx)
	p, err := maintenance.GetParams(ctx, a.dr)
	require.NoError(t, err)
	p.ListParallelism = 7
	duplicate := func(labels map[string]string, value any) {
		t.Helper()
		require.NoError(t, repo.WriteSession(ctx, a.dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
			_, err := w.PutManifest(ctx, labels, value)
			return err
		}))
	}
	duplicate(map[string]string{"type": "maintenance"}, p)
	overdue(t, b)
	s := status(t, b)
	require.True(t, s.Attention)
	require.Equal(t, "conflict", s.Issue)
	require.False(t, s.ThisComputer)
	require.ErrorIs(t, b.Run(ctx, maintenance.ModeAuto), ErrConflict)
	change := Change{Revision: s.Revision, Confirm: true, Mode: Manual, DeviceID: b.local.ID}
	require.ErrorIs(t, b.Update(ctx, change), ErrConflict)
	change.Resolve = true
	duplicate(preferenceLabels(), preference{Version: 1, Mode: Manual, Owner: a.profile(), OwnerID: a.local.ID})
	require.ErrorIs(t, b.Update(ctx, change), ErrConflict, "the initial confirmation cannot cover a new duplicate")
	s = status(t, b)
	require.True(t, s.Conflict)
	change.Revision = s.Revision
	require.NoError(t, b.Update(ctx, change))
	for _, d := range []*Manager{a, b, device(t, st, "c")} {
		s = status(t, d)
		require.False(t, s.Conflict)
		require.Equal(t, b.local.ID, s.OwnerID)
		require.Equal(t, Manual, s.Mode)
		for _, labels := range []map[string]string{{"type": "maintenance"}, preferenceLabels()} {
			md, err := d.dr.FindManifests(ctx, labels)
			require.NoError(t, err)
			require.Len(t, md, 1)
		}
		current, err := maintenance.GetParams(ctx, d.dr)
		require.NoError(t, err)
		require.Equal(t, 7, current.ListParallelism)
	}
}
