package upload

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/internal/mockfs"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotfs"
)

func TestIncrementalBackupRepairsMissingReferences(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		version    format.Version
		seed, tail []byte
	}{
		{"cached index list", format.FormatVersion1, []byte("original"), nil},
		{"small file", format.FormatVersion2, []byte("original"), nil},
		{"missing chunk", format.FormatVersion3, bytes.Repeat([]byte{1}, 1<<20), []byte("second chunk")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, env := repotesting.NewEnvironment(t, tc.version, repotesting.Options{
				ConnectOptions: func(o *repo.ConnectOptions) {
					o.CacheDirectory = t.TempDir()
					o.ContentCacheSizeBytes = 1 << 20
					o.MaxListCacheDuration = 30
				},
			})
			w := env.RepositoryWriter
			tree := policy.BuildTree(nil, policy.DefaultPolicy)

			// The folder changes after the file (or its first chunk) was saved.
			// The newer directory can remain readable if the earlier index is lost.
			source := mockfs.NewDirectory()
			source.AddFile("unchanged", tc.seed, defaultPermissions)
			older, err := NewUploader(w).Upload(ctx, source, tree, snapshot.SourceInfo{})
			require.NoError(t, err)
			require.NoError(t, w.Flush(ctx))
			indexes, err := w.IndexBlobs(ctx, false)
			require.NoError(t, err)
			require.Len(t, indexes, 1)

			want := append(bytes.Clone(tc.seed), tc.tail...)
			if len(tc.tail) > 0 {
				source.Remove("unchanged")
				source.AddFile("unchanged", want, defaultPermissions)
			}
			source.AddFile("healthy", []byte("intact"), defaultPermissions)

			first, err := NewUploader(w).Upload(ctx, source, tree, snapshot.SourceInfo{}, older)
			require.NoError(t, err)
			require.NoError(t, w.Flush(ctx))

			fileID := func(r repo.Repository) object.ID {
				t.Helper()
				root := testutil.EnsureType[fs.Directory](t, snapshotfs.EntryFromDirEntry(r, first.RootEntry))
				entry, err := root.Child(ctx, "unchanged")
				require.NoError(t, err)
				return testutil.EnsureType[object.HasObjectID](t, entry).ObjectID()
			}
			oid := fileID(w)
			_, indirect := oid.IndexObjectID()
			require.Equal(t, len(tc.tail) > 0, indirect)

			// A long-running server can still have the index in memory after
			// a different machine has stopped seeing it.
			next := env.MustOpenAnother(t)
			defer next.Close(ctx)
			require.NoError(t, env.RootStorage().DeleteBlob(ctx, indexes[0].BlobID))
			_, err = next.VerifyObject(ctx, oid)
			require.NoError(t, err)
			missing := env.MustConnectOpenAnother(t)
			defer missing.Close(ctx)
			_, err = missing.VerifyObject(ctx, fileID(missing))
			require.ErrorIs(t, err, content.ErrContentNotFound)

			second, err := NewUploader(next).Upload(ctx, source, tree, snapshot.SourceInfo{}, first)
			require.NoError(t, err)
			require.Equal(t, int32(1), second.Stats.CachedFiles)
			require.Equal(t, int32(1), second.Stats.NonCachedFiles)
			require.Equal(t, first.RootObjectID(), second.RootObjectID())
			require.NoError(t, next.Flush(ctx))

			// Read through the original directory on an independent installation.
			reader := env.MustConnectOpenAnother(t)
			defer reader.Close(ctx)
			r, err := reader.OpenObject(ctx, fileID(reader))
			require.NoError(t, err)
			defer r.Close()
			got, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, want, got)

			third, err := NewUploader(next).Upload(ctx, source, tree, snapshot.SourceInfo{}, second)
			require.NoError(t, err)
			require.Equal(t, int32(2), third.Stats.CachedFiles)
			require.Zero(t, third.Stats.NonCachedFiles)
		})
	}
}

type failingRefreshWriter struct {
	repo.DirectRepositoryWriter
}

func (f failingRefreshWriter) Refresh(context.Context) error {
	return errTest
}

func TestIncrementalBackupRequiresFreshIndex(t *testing.T) {
	t.Parallel()

	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	w := failingRefreshWriter{env.RepositoryWriter}
	tree := policy.BuildTree(nil, policy.DefaultPolicy)
	source := mockfs.NewDirectory()
	source.AddFile("file", []byte("unchanged"), defaultPermissions)

	first, err := NewUploader(w).Upload(ctx, source, tree, snapshot.SourceInfo{})
	require.NoError(t, err)
	require.NoError(t, w.Flush(ctx))

	second, err := NewUploader(w).Upload(ctx, source, tree, snapshot.SourceInfo{}, first)
	require.ErrorIs(t, err, errTest)
	require.Nil(t, second)
}

func TestIncrementalBackupDoesNotReuseDeletedContent(t *testing.T) {
	t.Parallel()

	for _, unreadable := range []bool{false, true} {
		name := "readable"
		if unreadable {
			name = "unreadable"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
			w := env.RepositoryWriter
			tree := policy.BuildTree(nil, policy.DefaultPolicy)
			source := mockfs.NewDirectory()
			source.AddFile("file", nil, defaultPermissions)
			first, err := NewUploader(w).Upload(ctx, source, tree, snapshot.SourceInfo{})
			require.NoError(t, err)
			require.NoError(t, w.Flush(ctx))

			root := testutil.EnsureType[fs.Directory](t, snapshotfs.EntryFromDirEntry(w, first.RootEntry))
			entry, err := root.Child(ctx, "file")
			require.NoError(t, err)
			cid, _, ok := testutil.EnsureType[object.HasObjectID](t, entry).ObjectID().ContentID()
			require.True(t, ok)
			require.NoError(t, w.ContentManager().DeleteContent(ctx, cid))
			require.NoError(t, w.Flush(ctx))
			info, err := w.ContentInfo(ctx, cid)
			require.NoError(t, err)
			require.True(t, info.Deleted)

			if unreadable {
				source.Remove("file")
				source.AddFileWithSource("file", defaultPermissions, func() (mockfs.ReaderSeekerCloser, error) {
					return nil, errTest
				})
			}

			second, err := NewUploader(w).Upload(ctx, source, tree, snapshot.SourceInfo{}, first)
			require.NoError(t, err)
			require.Zero(t, second.Stats.CachedFiles)
			if unreadable {
				require.Equal(t, 1, second.RootEntry.DirSummary.FatalErrorCount)
				return
			}

			require.Zero(t, second.RootEntry.DirSummary.FatalErrorCount)
			require.NoError(t, w.Flush(ctx))
			reader := env.MustOpenAnother(t)
			defer reader.Close(ctx)
			info, err = reader.ContentInfo(ctx, cid)
			require.NoError(t, err)
			require.False(t, info.Deleted)
		})
	}
}
