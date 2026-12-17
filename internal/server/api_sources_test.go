package server_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/apiclient"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
)

func TestDanglingSymlinkSource(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	cli := draftClient(t, ctx, env)

	for _, mode := range []string{"direct", "draft"} {
		t.Run(mode, func(t *testing.T) {
			src := env.LocalPathSourceInfo(filepath.Join(testutil.TempDirectory(t), "link"))
			const target = "missing target"
			err := os.Symlink(target, src.Path)
			if err != nil && runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			require.NoError(t, err)

			p := &policy.Policy{
				InitialSourceType: "symlink",
				SchedulingPolicy:  policy.SchedulingPolicy{Manual: policy.NewOptionalBool(true)},
			}
			if mode == "draft" {
				q := draftQuery(src)
				require.NoError(t, cli.Post(ctx, "policy/draft"+q, p, nil))
				require.NoError(t, cli.Post(ctx, "policy/draft/activate"+q, p, nil))
			} else {
				mustCreateSource(t, cli, src.Path, p)
			}

			_, err = serverapi.UploadSnapshots(ctx, cli, &src)
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				res, err := serverapi.ListSources(ctx, cli, &src)
				return err == nil && len(res.Sources) == 1 && res.Sources[0].LastSnapshot != nil
			}, 5*time.Second, 20*time.Millisecond)

			list, err := serverapi.ListSnapshots(ctx, cli, src, true)
			require.NoError(t, err)
			require.Len(t, list.Snapshots, 1)
			snap := list.Snapshots[0]
			require.Empty(t, snap.IncompleteReason)
			require.Equal(t, snapshot.EntryTypeSymlink, snap.RootEntryType)
			require.NotNil(t, snap.Summary)
			require.Equal(t, int64(1), snap.Summary.TotalSymlinkCount)
			data, err := serverapi.GetObject(ctx, cli, snap.RootEntry)
			require.NoError(t, err)
			require.Equal(t, target, string(data))
		})
	}
}

func TestSnapshotCounters(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	srvInfo := servertesting.StartServer(t, env, false)

	cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
		BaseURL:                             srvInfo.BaseURL,
		TrustedServerCertificateFingerprint: srvInfo.TrustedServerCertificateFingerprint,
		Username:                            servertesting.TestUIUsername,
		Password:                            servertesting.TestUIPassword,
	})

	require.NoError(t, err)
	require.NoError(t, cli.FetchCSRFTokenForTesting(ctx))

	dir := testutil.TempDirectory(t)
	si := env.LocalPathSourceInfo(dir)

	mustCreateSource(t, cli, dir, &policy.Policy{})
	require.Len(t, mustListSources(t, cli, &snapshot.SourceInfo{}), 1)

	mustSetPolicy(t, cli, si, &policy.Policy{
		FilesPolicy: policy.FilesPolicy{
			IgnoreRules: []string{"*.i"},
		},
	})

	require.NoError(t, os.WriteFile(filepath.Join(dir, "file-a"), []byte{1, 2}, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file-b"), []byte{1, 2, 3}, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file-c"), []byte{1, 2, 3, 4}, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file2.i"), []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "dir.i"), 0o755))

	eti, err := serverapi.Estimate(ctx, cli, &serverapi.EstimateRequest{
		Root: dir,
	})
	require.NoError(t, err)
	et := waitForTask(t, cli, eti.TaskID, 15*time.Second)

	require.Equal(t, et.Counters["Bytes"], uitask.BytesCounter(9))
	require.Equal(t, et.Counters["Directories"], uitask.SimpleCounter(1))
	require.Equal(t, et.Counters["Files"], uitask.SimpleCounter(3))
	require.Equal(t, et.Counters["Excluded Directories"], uitask.SimpleCounter(1))
	require.Equal(t, et.Counters["Excluded Files"], uitask.SimpleCounter(1))

	uresp, err := serverapi.UploadSnapshots(ctx, cli, &si)

	require.True(t, uresp.Sources[si.String()].Success)
	require.NoError(t, err)

	// wait until new task for the upload is created
	deadline := clock.Now().Add(30 * time.Second)

	latest := mustGetLatestTask(t, cli)
	for latest.TaskID == et.TaskID && clock.Now().Before(deadline) {
		time.Sleep(100 * time.Microsecond)

		latest = mustGetLatestTask(t, cli)
	}

	require.NotEqual(t, latest.TaskID, et.TaskID)

	ut := waitForTask(t, cli, mustGetLatestTask(t, cli).TaskID, 15*time.Second)

	t.Logf("got latest task: %v", ut)

	allTasks := mustListTasks(t, cli)

	for tid, tsk := range allTasks {
		t.Logf("allTasks[%v] =  %v", tid, tsk)
	}

	require.Equal(t, ut.Counters["Hashed Files"], uitask.SimpleCounter(3))
	require.Equal(t, ut.Counters["Hashed Bytes"], uitask.BytesCounter(9))
	require.Equal(t, ut.Counters["Excluded Directories"], uitask.SimpleCounter(1))
	require.Equal(t, ut.Counters["Excluded Files"], uitask.SimpleCounter(1))
	require.Equal(t, ut.Counters["Processed Files"], uitask.SimpleCounter(3))
}

func TestSourceRetainsFailedSnapshotTask(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	srvInfo := servertesting.StartServer(t, env, false)

	cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
		BaseURL:                             srvInfo.BaseURL,
		TrustedServerCertificateFingerprint: srvInfo.TrustedServerCertificateFingerprint,
		Username:                            servertesting.TestUIUsername,
		Password:                            servertesting.TestUIPassword,
	})
	require.NoError(t, err)
	require.NoError(t, cli.FetchCSRFTokenForTesting(ctx))

	dir := filepath.Join(testutil.TempDirectory(t), "source")
	require.NoError(t, os.Mkdir(dir, 0o755))
	si := env.LocalPathSourceInfo(dir)
	mustCreateSource(t, cli, dir, &policy.Policy{})
	require.NoError(t, os.Remove(dir))

	_, err = serverapi.UploadSnapshots(ctx, cli, &si)
	require.NoError(t, err)

	var failed *serverapi.SourceStatus
	require.Eventually(t, func() bool {
		sources := mustListSources(t, cli, &si)
		if len(sources) != 1 {
			return false
		}

		failed = sources[0]
		return failed.Status == "IDLE" && failed.LastSnapshotTask != nil && failed.LastSnapshotTask.Status == uitask.StatusFailed
	}, 15*time.Second, 10*time.Millisecond)

	require.Nil(t, failed.LastSnapshot)
	require.Empty(t, failed.CurrentTask)
	require.Contains(t, failed.LastSnapshotTask.ErrorMessage, "unable to create local filesystem")
	require.Contains(t, failed.LastSnapshotTask.ErrorMessage, dir)
	require.NotNil(t, failed.LastSnapshotTask.EndTime)
	failedTaskID := failed.LastSnapshotTask.TaskID

	// An unrelated task must not replace the source's last attempt.
	require.NoError(t, os.Mkdir(dir, 0o755))
	estimate, err := serverapi.Estimate(ctx, cli, &serverapi.EstimateRequest{Root: dir})
	require.NoError(t, err)
	waitForTask(t, cli, estimate.TaskID, 15*time.Second)
	require.Equal(t, failedTaskID, mustListSources(t, cli, &si)[0].LastSnapshotTask.TaskID)

	_, err = serverapi.UploadSnapshots(ctx, cli, &si)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		sources := mustListSources(t, cli, &si)
		if len(sources) != 1 {
			return false
		}

		status := sources[0]
		return status.Status == "IDLE" && status.LastSnapshotTask != nil &&
			status.LastSnapshotTask.TaskID != failedTaskID && status.LastSnapshotTask.Status == uitask.StatusSuccess &&
			status.LastSnapshotTask.ErrorMessage == "" && status.LastSnapshot != nil
	}, 15*time.Second, 10*time.Millisecond)
}

func TestSourceRefreshesAfterPolicy(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	srvInfo := servertesting.StartServer(t, env, false)

	_ = ctx

	cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
		BaseURL:                             srvInfo.BaseURL,
		TrustedServerCertificateFingerprint: srvInfo.TrustedServerCertificateFingerprint,
		Username:                            servertesting.TestUIUsername,
		Password:                            servertesting.TestUIPassword,
	})

	require.NoError(t, err)
	require.NoError(t, cli.FetchCSRFTokenForTesting(ctx))

	dir := testutil.TempDirectory(t)
	si := env.LocalPathSourceInfo(dir)

	currentHour := clock.Now().Hour()

	mustCreateSource(t, cli, dir, &policy.Policy{
		InitialSourceType: "directory",
		SchedulingPolicy: policy.SchedulingPolicy{
			TimesOfDay: []policy.TimeOfDay{
				{Hour: (currentHour + 2) % 24, Minute: 33},
			},
			RunMissed: policy.NewOptionalBool(false),
		},
	})

	sources := mustListSources(t, cli, &snapshot.SourceInfo{})
	require.Len(t, sources, 1)
	require.NotNil(t, sources[0].NextSnapshotTime)
	require.Equal(t, 33, sources[0].NextSnapshotTime.Minute())
	require.Equal(t, "directory", sources[0].InitialSourceType)

	mustSetPolicy(t, cli, si, &policy.Policy{
		InitialSourceType: "file",
		SchedulingPolicy: policy.SchedulingPolicy{
			TimesOfDay: []policy.TimeOfDay{
				{Hour: (currentHour + 2) % 24, Minute: 55},
			},
			RunMissed: policy.NewOptionalBool(false),
		},
	})

	// make sure that soon after setting policy, the next snapshot time is up-to-date.
	match := false

	for range 15 {
		sources = mustListSources(t, cli, &snapshot.SourceInfo{})
		require.Len(t, sources, 1)
		require.NotNil(t, sources[0].NextSnapshotTime)

		if sources[0].NextSnapshotTime.Minute() == 55 && sources[0].InitialSourceType == "file" {
			match = true
			break
		}

		time.Sleep(time.Second)
	}

	require.True(t, match)
}

func TestBackupOutcomeSurvivesServerRestart(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	dir := filepath.Join(t.TempDir(), "source")
	si := env.LocalPathSourceInfo(dir)
	var outcomeID string
	start := func(t *testing.T) *apiclient.KopiaAPIClient {
		t.Helper()
		info := servertesting.StartServer(t, env, false)
		cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
			BaseURL: info.BaseURL, Username: servertesting.TestUIUsername, Password: servertesting.TestUIPassword,
		})
		require.NoError(t, err)
		require.NoError(t, cli.FetchCSRFTokenForTesting(ctx))
		return cli
	}
	t.Run("failed backup", func(t *testing.T) {
		cli := start(t)
		require.NoError(t, os.Mkdir(dir, 0o755))
		mustCreateSource(t, cli, dir, &policy.Policy{})
		require.NoError(t, os.Remove(dir))
		_, err := serverapi.UploadSnapshots(ctx, cli, &si)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			sources := mustListSources(t, cli, &si)
			if len(sources) != 1 || sources[0].Status != "IDLE" || sources[0].LastBackupOutcome == nil {
				return false
			}
			result := sources[0].LastBackupOutcome
			require.Equal(t, "FAILED", result.Status)
			require.Contains(t, result.ErrorMessage, dir)
			outcomeID = result.ID
			return true
		}, 15*time.Second, 10*time.Millisecond)
	})
	t.Run("restart and successful retry", func(t *testing.T) {
		cli := start(t)
		sources := mustListSources(t, cli, &si)
		require.Len(t, sources, 1)
		require.Nil(t, sources[0].LastSnapshotTask)
		require.Nil(t, sources[0].LastSnapshot)
		require.NotNil(t, sources[0].LastBackupOutcome)
		require.Equal(t, outcomeID, sources[0].LastBackupOutcome.ID)
		require.Equal(t, "FAILED", sources[0].LastBackupOutcome.Status)
		require.NoError(t, os.Mkdir(dir, 0o755))
		_, err := serverapi.UploadSnapshots(ctx, cli, &si)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			sources := mustListSources(t, cli, &si)
			if len(sources) != 1 || sources[0].Status != "IDLE" || sources[0].LastBackupOutcome == nil {
				return false
			}
			result := sources[0].LastBackupOutcome
			if result.Status != "SUCCESS" {
				return false
			}
			require.NotEqual(t, outcomeID, result.ID)
			require.Empty(t, result.ErrorMessage)
			outcomeID = result.ID
			return true
		}, 15*time.Second, 10*time.Millisecond)
	})
	t.Run("recovery survives restart", func(t *testing.T) {
		cli := start(t)
		sources := mustListSources(t, cli, &si)
		require.Len(t, sources, 1)
		require.Nil(t, sources[0].LastSnapshotTask)
		require.NotNil(t, sources[0].LastBackupOutcome)
		require.Equal(t, outcomeID, sources[0].LastBackupOutcome.ID)
		require.Equal(t, "SUCCESS", sources[0].LastBackupOutcome.Status)
	})
}
