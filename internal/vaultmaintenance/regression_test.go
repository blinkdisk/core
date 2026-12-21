package vaultmaintenance

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotfs"
)

func TestMissingContentsBlockSubsequentCompaction(t *testing.T) {
	start := time.Now()
	now := start
	var offset atomic.Int64
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant, repotesting.Options{
		NewRepositoryOptions: func(o *repo.NewRepositoryOptions) { o.UniqueID = []byte(vaultID) },
		OpenOptions: func(o *repo.Options) {
			o.TimeNowFunc = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		},
	})
	dr := env.Repository.(repo.DirectRepository)
	p := maintenance.DefaultParams()
	p.Owner = dr.ClientOptions().UsernameAtHost()
	m := New(dr, vaultID, "")
	require.NoError(t, repo.WriteSession(ctx, dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		if err := maintenance.SetParams(ctx, w, &p); err != nil {
			return err
		}
		return m.Initialize(ctx, w)
	}))
	require.NoError(t, m.Run(ctx, maintenance.ModeAuto))
	st, err := m.Status(ctx)
	require.NoError(t, err)
	require.False(t, st.LastFull.IsZero())
	firstFull := st.LastFull
	id, err := object.ParseID("k6512345678901234567890123456789065123456789012345678901234567890")
	require.NoError(t, err)
	require.NoError(t, repo.WriteSession(ctx, dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		_, err := snapshot.SaveSnapshot(ctx, w, &snapshot.Manifest{Source: env.LocalPathSourceInfo("/testdata"), StartTime: fs.UTCTimestampFromTime(now), EndTime: fs.UTCTimestampFromTime(now), RootEntry: &snapshot.DirEntry{Name: "testdata", Type: "d", ObjectID: id, DirSummary: &fs.DirectorySummary{}}})
		return err
	}))
	offset.Store(int64(24*time.Hour + time.Minute))
	require.ErrorContains(t, m.Run(ctx, maintenance.ModeAuto), "content not found")
	st, err = m.Status(ctx)
	require.NoError(t, err)
	require.True(t, st.Attention)
	require.Equal(t, "index", st.Issue)
	require.True(t, st.Failed)
	offset.Add(int64(61 * time.Minute))
	next, err := m.Next(ctx)
	require.NoError(t, err)
	require.True(t, next.IsZero())
	require.ErrorContains(t, m.Run(ctx, maintenance.ModeAuto), "index error")
	st, err = New(dr, vaultID, "").Status(ctx)
	require.NoError(t, err)
	require.True(t, st.LastFull.Equal(firstFull))
	require.True(t, st.LastQuick.IsZero())
	require.True(t, st.Attention)
	require.Equal(t, "index", st.Issue)
}

func TestOwnershipChangeWithClockSkew(t *testing.T) {
	for _, offset := range []time.Duration{0, -2 * time.Second, 2 * time.Second} {
		t.Run(offset.String(), func(t *testing.T) {
			ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant, repotesting.Options{
				NewRepositoryOptions: func(o *repo.NewRepositoryOptions) { o.UniqueID = []byte(vaultID) },
				ConnectOptions:       func(o *repo.ConnectOptions) { o.Username = "tester"; o.Hostname = "laptop" },
			})
			dr := env.Repository.(repo.DirectRepository)
			p := maintenance.DefaultParams()
			p.Owner = dr.ClientOptions().UsernameAtHost()
			m := New(dr, vaultID, "")
			require.NoError(t, repo.WriteSession(ctx, dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
				if err := maintenance.SetParams(ctx, w, &p); err != nil {
					return err
				}
				return m.Initialize(ctx, w)
			}))
			open := func(clockOffset time.Duration) repo.DirectRepository {
				filename := filepath.Join(t.TempDir(), "other.config")
				require.NoError(t, repo.Connect(ctx, filename, env.RepositoryWriter.BlobStorage(), env.Password, &repo.ConnectOptions{ClientOptions: repo.ClientOptions{Username: "tester", Hostname: "newpc"}, CachingOptions: content.CachingOptions{CacheDirectory: t.TempDir()}}))
				fresh, err := repo.Open(ctx, filename, env.Password, &repo.Options{TimeNowFunc: func() time.Time { return time.Now().Add(clockOffset) }})
				require.NoError(t, err)
				t.Cleanup(func() { fresh.Close(ctx) })
				return fresh.(repo.DirectRepository)
			}
			other := open(offset)
			newMgr := New(other, vaultID, "")
			st, err := newMgr.Status(ctx)
			require.NoError(t, err)
			err = newMgr.Update(ctx, Change{Revision: st.Revision, Mode: Manual, DeviceID: st.LocalID, Confirm: true})
			// Refusing a change safely on a lagging clock is valid, as long as it leaves the old state intact.
			wantOwner := "tester@newpc"
			if offset < 0 {
				require.ErrorIs(t, err, ErrClock)
				wantOwner = "tester@laptop"
			} else {
				require.NoError(t, err)
			}
			for _, d := range []struct {
				name string
				dr   repo.DirectRepository
			}{{"changer", other}, {"third", open(0)}, {"original", dr}} {
				require.NoError(t, d.dr.Refresh(ctx))
				prefs, e := d.dr.FindManifests(ctx, preferenceLabels())
				require.NoError(t, e)
				params, e := d.dr.FindManifests(ctx, map[string]string{"type": "maintenance"})
				require.NoError(t, e)
				v := New(d.dr, vaultID, "")
				s, e := v.Status(ctx)
				require.NoError(t, e, "client %s, %d preferences and %d native parameters", d.name, len(prefs), len(params))
				require.Len(t, prefs, 1)
				require.Len(t, params, 1)
				require.Equal(t, wantOwner, s.Owner)
				native, e := maintenance.GetParams(ctx, d.dr)
				require.NoError(t, e)
				require.Equal(t, wantOwner, native.Owner)
			}
		})
	}
}

type snapshotListing struct {
	repo.DirectRepository
	before func() error
}

func (r snapshotListing) FindManifests(ctx context.Context, labels map[string]string) ([]*manifest.EntryMetadata, error) {
	if labels["type"] == snapshot.ManifestType {
		if err := r.before(); err != nil {
			return nil, err
		}
	}
	return r.DirectRepository.FindManifests(ctx, labels)
}

func TestHandoffRechecksAfterRepairAndRetriesTransientFailures(t *testing.T) {
	ctx := t.Context()
	st := testStorage(t, vaultID)
	old := device(t, st, "old")
	setup(t, old, true)
	laptop := device(t, st, "new")
	base := laptop.dr
	laptop.dr = snapshotListing{base, func() error { return context.DeadlineExceeded }}
	laptop.RequireVerification()
	s := status(t, laptop)
	confirm := Change{Revision: s.Revision, Mode: Manual, DeviceID: laptop.local.ID, Confirm: true}
	require.ErrorIs(t, laptop.Update(ctx, confirm), context.DeadlineExceeded)
	require.NotZero(t, New(base, vaultID, "").recheck.Load())
	require.Empty(t, status(t, laptop).Issue)
	require.Equal(t, old.profile(), status(t, old).Owner)
	laptop.dr = base
	// A persisted warning from the old computer survives a later successful
	// index refresh. Only the user's confirmed local transfer may clear it.
	before, err := old.read(ctx, old.dr)
	require.NoError(t, err)
	before.InvalidIndex = true
	require.NoError(t, repo.WriteSession(ctx, old.dr, repo.WriteSessionOptions{}, before.preference.save))
	overdue(t, old)
	laptop.BackupSucceeded(ctx)
	require.Equal(t, "index", status(t, laptop).Issue)
	require.ErrorIs(t, laptop.Run(ctx, maintenance.ModeAuto), ErrIndex)
	require.Equal(t, old.profile(), status(t, laptop).Owner)
	require.NoError(t, laptop.Update(ctx, confirm))
	after := status(t, old)
	require.Empty(t, after.Issue)
	require.Equal(t, laptop.profile(), after.Owner)
	require.Zero(t, New(base, vaultID, "").recheck.Load())
}

func TestRestoreFailureDuringVerificationRequiresAnotherCheck(t *testing.T) {
	ctx := t.Context()
	m := device(t, testStorage(t, vaultID), "owner")
	setup(t, m, true)
	base := m.dr
	m.dr = snapshotListing{base, func() error {
		m.RequireVerification()
		return nil
	}}
	m.RequireVerification()
	require.ErrorIs(t, m.Run(ctx, maintenance.ModeAuto), ErrBusy)
	reopened := New(base, vaultID, "")
	require.NotZero(t, reopened.recheck.Load())
	require.True(t, status(t, reopened).LastFull.IsZero())
	require.NoError(t, reopened.Run(ctx, maintenance.ModeAuto))
	require.Zero(t, New(base, vaultID, "").recheck.Load())
	require.False(t, status(t, reopened).LastFull.IsZero())
}

func TestLegacyProfileWithNoScheduleRequiresConfirmation(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant, repotesting.Options{
		NewRepositoryOptions: func(o *repo.NewRepositoryOptions) { o.UniqueID = []byte("strg_0123456789abcdef01234567") },
	})
	dr := env.Repository.(repo.DirectRepository)
	previous, err := repo.Open(ctx, env.ConfigFile(), env.Password, &repo.Options{TimeNowFunc: func() time.Time { return time.Now().Add(-20 * 24 * time.Hour) }})
	require.NoError(t, err)
	p := maintenance.DefaultParams()
	p.Owner = "prf_previous@dev_previous"
	require.NoError(t, repo.WriteSession(ctx, previous, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return maintenance.SetParams(ctx, w, &p)
	}))
	require.NoError(t, previous.Close(ctx))
	m := New(dr, vaultID, "")
	m.BackupSucceeded(ctx)
	s := status(t, m)
	require.True(t, s.Attention)
	require.True(t, s.Legacy)
	require.False(t, s.Coordinated)
	require.True(t, s.NextFull.IsZero())
	require.Equal(t, p.Owner, s.Owner)
	next, err := m.Next(ctx)
	require.NoError(t, err)
	require.True(t, next.IsZero())
	require.NoError(t, m.Update(ctx, Change{Revision: s.Revision, Mode: Automatic, DeviceID: m.local.ID, Confirm: true}))
	require.True(t, status(t, m).ThisComputer)
	require.NoError(t, m.Run(ctx, maintenance.ModeAuto))
	require.False(t, status(t, m).LastFull.IsZero())
}

// Two child checks must fail in the same walk, even on a lightly loaded test runner.
type concurrentMissingObjects struct {
	repo.DirectRepository
	missing    atomic.Int32
	both       chan struct{}
	unreadable map[object.ID]bool
}

func (r *concurrentMissingObjects) synchronize(ctx context.Context) {
	if r.missing.Add(1) == 2 {
		close(r.both)
	}
	select {
	case <-r.both:
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
}

func (r *concurrentMissingObjects) OpenObject(ctx context.Context, id object.ID) (object.Reader, error) {
	if r.unreadable[id] {
		r.synchronize(ctx)
		return nil, object.ErrObjectNotFound
	}
	return r.DirectRepository.OpenObject(ctx, id)
}

func (r *concurrentMissingObjects) VerifyObject(ctx context.Context, id object.ID) ([]content.ID, error) {
	ids, err := r.DirectRepository.VerifyObject(ctx, id)
	if err != nil {
		r.synchronize(ctx)
	}
	return ids, err
}

func TestSeveralMissingFilesBlockHandoff(t *testing.T) {
	testConcurrentMissingObjects(t, false)
}

func TestSeveralUnreadableDirectoriesBlockHandoff(t *testing.T) {
	testConcurrentMissingObjects(t, true)
}

func testConcurrentMissingObjects(t *testing.T, directories bool) {
	const id = vaultID
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant, repotesting.Options{
		NewRepositoryOptions: func(o *repo.NewRepositoryOptions) { o.UniqueID = []byte(id) },
	})
	dr := &concurrentMissingObjects{DirectRepository: env.Repository.(repo.DirectRepository), both: make(chan struct{}), unreadable: map[object.ID]bool{}}
	m := New(dr, id, "")
	p := maintenance.DefaultParams()
	p.Owner = "test@retired"
	stamp := fs.UTCTimestampFromTime(dr.Time())
	require.NoError(t, repo.WriteSession(ctx, dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		if err := maintenance.SetParams(ctx, w, &p); err != nil {
			return err
		}
		var builder snapshotfs.DirManifestBuilder
		for i := 1; i <= 4; i++ {
			name := fmt.Sprintf("example-%02d", i)
			if directories {
				// Index entries are intact, but reading the directories fails.
				var child snapshotfs.DirManifestBuilder
				dir := child.Build(fs.UTCTimestampFromTime(w.Time().Add(time.Duration(i)*time.Hour)), "")
				oid, err := snapshotfs.WriteDirManifest(ctx, w, name, dir, "")
				if err != nil {
					return err
				}
				dr.unreadable[oid] = true
				builder.AddEntry(&snapshot.DirEntry{Name: name, Type: snapshot.EntryTypeDirectory, ModTime: stamp, ObjectID: oid, DirSummary: dir.Summary})
			} else {
				oid, err := object.ParseID(fmt.Sprintf("%064x", i))
				if err != nil {
					return err
				}
				builder.AddEntry(&snapshot.DirEntry{Name: name, Type: snapshot.EntryTypeFile, FileSize: 16, ModTime: stamp, ObjectID: oid})
			}
		}
		dir := builder.Build(stamp, "")
		root, err := snapshotfs.WriteDirManifest(ctx, w, "folder", dir, "")
		if err != nil {
			return err
		}
		_, err = snapshot.SaveSnapshot(ctx, w, &snapshot.Manifest{
			Source: env.LocalPathSourceInfo("/folder"), StartTime: stamp, EndTime: stamp,
			RootEntry: &snapshot.DirEntry{Name: "folder", Type: snapshot.EntryTypeDirectory, ObjectID: root, DirSummary: dir.Summary},
		})
		return err
	}))
	before, err := m.Status(ctx)
	require.NoError(t, err)
	m.RequireVerification()
	m = New(dr, id, "") // restart after the restore failure, before maintenance
	err = m.Update(ctx, Change{Revision: before.Revision, Mode: Manual, DeviceID: before.LocalID, Confirm: true})
	require.GreaterOrEqual(t, dr.missing.Load(), int32(2))
	require.ErrorIs(t, err, ErrIndex)
	after, err := m.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, p.Owner, after.Owner)
	require.True(t, after.Attention)
	require.Equal(t, "index", after.Issue)
	reopened := New(dr, id, "")
	status, err := reopened.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "index", status.Issue, "a restart must not clear a failed preflight")
	next, err := reopened.Next(ctx)
	require.NoError(t, err)
	require.True(t, next.IsZero())
}

func TestStaleListingCannotOverwriteNewAssignment(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, format.FormatVersion1, repotesting.Options{
		NewRepositoryOptions: func(o *repo.NewRepositoryOptions) { o.UniqueID = []byte(vaultID) },
	})
	a := New(env.Repository.(repo.DirectRepository), vaultID, "")
	setup(t, a, true)

	file := filepath.Join(t.TempDir(), "laptop.config")
	require.NoError(t, repo.Connect(ctx, file, env.RepositoryWriter.BlobStorage(), env.Password, &repo.ConnectOptions{
		ClientOptions: repo.ClientOptions{Username: "ana", Hostname: "laptop"},
		CachingOptions: content.CachingOptions{
			CacheDirectory: t.TempDir(), ContentCacheSizeBytes: 64 << 20, MaxListCacheDuration: 30,
		},
	}))
	r, err := repo.Open(ctx, file, env.Password, &repo.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close(context.Background()) })
	b := New(r.(repo.DirectRepository), vaultID, "")
	s := status(t, b)
	require.Equal(t, Automatic, s.Mode)
	require.NoError(t, a.Update(ctx, Change{Revision: s.Revision, Mode: Manual, DeviceID: a.local.ID, Confirm: true}))
	require.Equal(t, Manual, status(t, a).Mode)

	// The regular list cache still contains Auto. A stale change on B must be rejected under the claim.
	err = b.Update(ctx, Change{Revision: s.Revision, Mode: Manual, DeviceID: b.local.ID, Confirm: true})
	require.ErrorIs(t, err, ErrConflict)
	require.NoError(t, b.Refresh(ctx))
	got, err := b.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, Manual, got.Mode)
	require.Equal(t, a.local.ID, got.OwnerID)
	require.Equal(t, a.local.ID, status(t, a).OwnerID)
}
