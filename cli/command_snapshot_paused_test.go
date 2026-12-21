package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/cli"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/tests/testenv"
)

func TestSnapshotCreatePolicyPaused(t *testing.T) {
	e := testenv.NewCLITest(t, testenv.RepoFormatNotImportant, testenv.NewInProcRunner(t))
	defer e.RunAndExpectSuccess(t, "repo", "disconnect")
	e.RunAndExpectSuccess(t, "repo", "create", "filesystem", "--path", e.RepoDir, "--cache-directory", t.TempDir(),
		"--override-username=user", "--override-hostname=host")

	held, other := testutil.TempDirectory(t), testutil.TempDirectory(t)
	var initial snapshot.Manifest
	testutil.MustParseJSONLines(t, e.RunAndExpectSuccess(t, "snapshot", "create", held, "--json"), &initial)

	data, err := json.Marshal(map[string]policy.Policy{initial.Source.String(): {Paused: true}})
	require.NoError(t, err)
	policyFile := filepath.Join(t.TempDir(), "hold.json")
	require.NoError(t, os.WriteFile(policyFile, data, 0o600))
	e.RunAndExpectSuccess(t, "policy", "import", "--from-file", policyFile)

	e.RunAndExpectFailure(t, "snapshot", "create", held)
	for _, sources := range [][]string{{held, other}, {"--all"}} {
		args := append([]string{"snapshot", "create", "--json"}, sources...)
		var created snapshot.Manifest
		testutil.MustParseJSONLines(t, e.RunAndExpectSuccess(t, args...), &created)
		require.Equal(t, other, created.Source.Path)
	}

	var history []cli.SnapshotManifest
	testutil.MustParseJSONLines(t, e.RunAndExpectSuccess(t, "snapshot", "list", held, "--json"), &history)
	require.Len(t, history, 1)
	require.Equal(t, initial.ID, history[0].ID)
}
