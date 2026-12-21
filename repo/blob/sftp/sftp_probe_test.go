//go:build !no_extra_providers

package sftp

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/repo/blob"
)

type storagePathFixture struct {
	statErr error
	created bool
}

func (f *storagePathFixture) Stat(string) (os.FileInfo, error) {
	return nil, f.statErr
}

func (f *storagePathFixture) MkdirAll(string) error {
	f.created = true
	return nil
}

func TestProbeDoesNotCreateStoragePath(t *testing.T) {
	opts := &Options{Path: "/vault"}
	opts.RequireExistingStorage()
	f := &storagePathFixture{statErr: os.ErrNotExist}
	require.ErrorIs(t, prepareStoragePath(f, opts), blob.ErrBlobNotFound)
	require.False(t, f.created)

	f.statErr = os.ErrPermission
	require.ErrorIs(t, prepareStoragePath(f, opts), os.ErrPermission)
	require.False(t, f.created)

	f.statErr = os.ErrNotExist
	require.NoError(t, prepareStoragePath(f, &Options{Path: opts.Path}))
	require.True(t, f.created)
}
