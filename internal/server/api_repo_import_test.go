package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/blob/sharded"
	"github.com/kopia/kopia/repo/format"
)

func importStorage(path string) blob.ConnectionInfo {
	return blob.ConnectionInfo{Type: "filesystem", Config: &filesystem.Options{Path: path}}
}

func initializeImportFixture(t *testing.T, path string, id []byte, legacy bool) {
	t.Helper()

	st, err := blob.NewStorage(t.Context(), importStorage(path), true)
	require.NoError(t, err)
	require.NoError(t, repo.Initialize(t.Context(), st, &repo.NewRepositoryOptions{UniqueID: id}, "test-password"))
	require.NoError(t, st.Close(t.Context()))
	if legacy {
		for _, name := range []string{"repository.f", "blobcfg.f"} {
			require.NoError(t, os.Rename(filepath.Join(path, "kopia."+name), filepath.Join(path, "blinkdisk."+name)))
		}
		require.NoError(t, os.Remove(filepath.Join(path, sharded.ParametersFile)))
	}
}

func TestImportProbeNoWrites(t *testing.T) {
	dir := t.TempDir()
	probe := func(password string, probeOnly bool) (any, *apiError) {
		t.Helper()

		body, err := json.Marshal(serverapi.CheckRepositoryExistsRequest{
			Storage: importStorage(dir), Password: password, ProbeOnly: probeOnly,
		})
		require.NoError(t, err)

		return handleRepoExists(t.Context(), requestContext{body: body})
	}

	_, apiErr := probe("", true)
	require.Equal(t, serverapi.ErrorNotInitialized, apiErr.apiErrorCode)
	require.Empty(t, directoryContents(t, dir))

	id := bytes.Repeat([]byte{0xfc, 0x00, 0xab, 0xff}, 8)
	initializeImportFixture(t, dir, id, true)
	original := directoryContents(t, dir)
	body, err := json.Marshal(serverapi.CheckRepositoryExistsRequest{
		Storage: importStorage(dir), ExpectedUniqueID: []byte("different"), Password: "also-wrong",
	})
	require.NoError(t, err)
	_, apiErr = handleRepoExists(t.Context(), requestContext{body: body})
	require.Equal(t, serverapi.ErrorRepositoryIDMismatch, apiErr.apiErrorCode)
	require.Equal(t, original, directoryContents(t, dir))

	for _, password := range []string{"", "test-password", "wrong"} {
		resp, apiErr := probe(password, true)
		if password == "wrong" {
			require.Equal(t, serverapi.ErrorInvalidPassword, apiErr.apiErrorCode)
		} else {
			require.Nil(t, apiErr)
			require.Equal(t, &serverapi.CheckRepositoryExistsResponse{UniqueID: base64.StdEncoding.EncodeToString(id)}, resp)
		}

		require.Equal(t, original, directoryContents(t, dir))
	}

	// Normal validation still performs the existing migration.
	_, apiErr = probe("", false)
	require.Nil(t, apiErr)
	require.FileExists(t, filepath.Join(dir, "kopia.repository.f"))
	require.FileExists(t, filepath.Join(dir, "kopia.blobcfg.f"))
}

func directoryContents(t *testing.T, path string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(path)
	require.NoError(t, err)
	files := map[string][]byte{}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(path, entry.Name()))
		require.NoError(t, err)
		files[entry.Name()] = raw
	}
	return files
}

func TestImportConnectRequiresMatchingRepository(t *testing.T) {
	ctx := t.Context()
	storage := t.TempDir()
	config := filepath.Join(t.TempDir(), "kopia.config")
	s := newPauseServer(t, pauseOff, config)
	s.options.ConnectOptions = &repo.ConnectOptions{}
	s.options.ConnectOptions.CacheDirectory = t.TempDir()
	s.options.ConnectOptions.ContentCacheSizeBytes = 1 << 20

	connect := func(expected []byte) (any, *apiError) {
		t.Helper()
		body, err := json.Marshal(serverapi.ConnectRepositoryRequest{
			Storage: importStorage(storage), Password: "test-password", ExpectedUniqueID: expected,
		})
		require.NoError(t, err)
		return handleRepoConnect(ctx, requestContext{srv: s, body: body})
	}

	id := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef}, 8)
	other := bytes.Repeat([]byte{0x42}, 32)
	_, apiErr := connect(id)
	require.Equal(t, serverapi.ErrorNotInitialized, apiErr.apiErrorCode)
	require.Empty(t, directoryContents(t, storage))
	require.NoFileExists(t, config)

	initializeImportFixture(t, storage, id, true)
	original := directoryContents(t, storage)
	_, apiErr = connect(other)
	require.Equal(t, serverapi.ErrorRepositoryIDMismatch, apiErr.apiErrorCode)
	require.Equal(t, original, directoryContents(t, storage))
	require.NoFileExists(t, config)

	response, apiErr := connect(id)
	require.Nil(t, apiErr)
	status := response.(*serverapi.StatusResponse)
	require.True(t, status.Connected)
	require.Empty(t, status.InitRepoTaskID)
	require.Equal(t, base64.StdEncoding.EncodeToString(id), status.UniqueID)
	require.Equal(t, format.FormatVersion3, status.FormatVersion)
	require.FileExists(t, filepath.Join(storage, "kopia.repository.f"))
	require.NoError(t, s.SetRepository(ctx, nil))

	// A new repository at the very same path with the same password must
	// not be opened using the old cached format.
	replacement := t.TempDir()
	initializeImportFixture(t, replacement, other, false)
	for _, name := range []string{"kopia.repository.f", "kopia.blobcfg.f"} {
		data, err := os.ReadFile(filepath.Join(replacement, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(storage, name), data, 0o600))
	}
	_, err := repo.Open(ctx, config, "test-password", nil)
	require.ErrorIs(t, err, repo.ErrRepositoryIDMismatch)
}
