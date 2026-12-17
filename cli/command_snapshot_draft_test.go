package cli_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/tests/testenv"
)

func TestSnapshotCreatePendingDraft(t *testing.T) {
	e := testenv.NewCLITest(t, testenv.RepoFormatNotImportant, testenv.NewInProcRunner(t))
	defer e.RunAndExpectSuccess(t, "repo", "disconnect")
	e.RunAndExpectSuccess(t, "repo", "create", "filesystem", "--path", e.RepoDir, "--cache-directory", t.TempDir(),
		"--override-username=user", "--override-hostname=host")

	ctx := e.RunContext
	rep, err := repo.Open(ctx, filepath.Join(e.ConfigDir, ".kopia.config"), testenv.TestRepoPassword, nil)
	require.NoError(t, err)
	src := snapshot.SourceInfo{Host: "host", UserName: "user", Path: testutil.TempDirectory(t)}
	require.NoError(t, repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "draft"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return policy.SaveDraft(ctx, w, src, &policy.Policy{}, policy.Draft{})
	}))
	require.NoError(t, rep.Close(ctx))
	_, stderr := e.RunAndExpectFailure(t, "snapshot", "create", src.Path)
	require.Contains(t, strings.Join(stderr, "\n"), "finish or discard the draft")
	e.RunAndExpectFailure(t, "snapshot", "create", "--all")
}
