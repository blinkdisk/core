package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
)

func writePausePolicy(t *testing.T, rep repo.Repository, target snapshot.SourceInfo, pol *policy.Policy) {
	t.Helper()

	require.NoError(t, repo.WriteSession(t.Context(), rep, repo.WriteSessionOptions{Purpose: "test hold"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return policy.SetPolicy(ctx, w, target, pol)
	}))
}

func TestSourcePolicyPauseBulkAndRemote(t *testing.T) {
	ctx, env, src := setupPauseSource(t, true)
	rep := env.Repository
	child := env.LocalPathSourceInfo(filepath.Join(src.Path, "nested"))
	require.NoError(t, os.Mkdir(child.Path, 0o700))
	remote := snapshot.SourceInfo{Host: "other", UserName: "someone", Path: "/other"}
	manual := policy.SchedulingPolicy{Manual: policy.NewOptionalBool(true)}
	writePausePolicy(t, rep, src, &policy.Policy{Paused: true, SchedulingPolicy: manual})
	writePausePolicy(t, rep, child, &policy.Policy{SchedulingPolicy: manual})
	writePausePolicy(t, rep, remote, &policy.Policy{SchedulingPolicy: manual})

	s := newPauseServer(t, pauseOff, env.ConfigFile())
	require.NoError(t, s.SetRepository(ctx, rep))
	managers := s.snapshotAllSourceManagers()
	parent := managers[src]
	require.True(t, parent.Status().PolicyPaused)
	require.Equal(t, "PAUSED", parent.Status().Status)
	parent.setNextSnapshotTime(clock.Now())
	parent.scheduleAutomaticSnapshot()
	require.False(t, parent.requestSnapshot(ctx))
	require.Nil(t, parent.Status().NextSnapshotTime)
	require.Empty(t, parent.snapshotRequests)

	upload := func(query string) (any, *apiError) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sources/upload?"+query, nil)

		return handleUpload(ctx, requestContext{srv: s, req: req})
	}
	_, apiErr := upload("path=" + url.QueryEscape(src.Path))
	require.Equal(t, serverapi.ErrorBackupsPaused, apiErr.apiErrorCode)
	resp, apiErr := upload("")
	require.Nil(t, apiErr)
	require.Equal(t, &serverapi.MultipleSourceActionResponse{
		Sources: map[string]serverapi.SourceActionResponse{child.String(): {Success: true}},
	}, resp)
	waitForSnapshot(t, managers[child])
	require.Nil(t, parent.Status().LastSnapshotTask)

	writePausePolicy(t, rep, policy.GlobalPolicySourceInfo, &policy.Policy{Paused: true})
	_, apiErr = handleRepoSync(ctx, requestContext{srv: s})
	require.Nil(t, apiErr)
	for _, sm := range managers {
		require.True(t, sm.Status().PolicyPaused)
		require.Equal(t, "PAUSED", sm.Status().Status)
	}
	_, apiErr = upload("")
	require.Equal(t, serverapi.ErrorBackupsPaused, apiErr.apiErrorCode)

	writePausePolicy(t, rep, policy.GlobalPolicySourceInfo, &policy.Policy{})
	s.Refresh()
	require.True(t, parent.Status().PolicyPaused)
	require.False(t, managers[child].Status().PolicyPaused)
	require.Equal(t, "REMOTE", managers[remote].Status().Status)
	require.NotNil(t, managers[child].Status().LastSnapshot)
}

func TestSourcePolicyPauseDuringCreation(t *testing.T) {
	ctx, env, src := setupPauseSource(t, true)
	rep := env.Repository
	manual := policy.SchedulingPolicy{Manual: policy.NewOptionalBool(true)}
	writePausePolicy(t, rep, src, &policy.Policy{Paused: true, SchedulingPolicy: manual})
	s := newPauseServer(t, pauseOff, env.ConfigFile())
	require.NoError(t, s.SetRepository(ctx, rep))
	create := func(path string, initial bool) *apiError {
		body, err := json.Marshal(serverapi.CreateSnapshotSourceRequest{
			Path: path, Policy: &policy.Policy{SchedulingPolicy: manual}, CreateSnapshot: initial,
		})
		require.NoError(t, err)
		_, apiErr := handleSourcesCreate(ctx, requestContext{srv: s, rep: rep, body: body})

		return apiErr
	}
	require.Equal(t, serverapi.ErrorBackupsPaused, create(src.Path, true).apiErrorCode)
	require.Nil(t, create(src.Path, false))
	require.True(t, s.snapshotAllSourceManagers()[src].Status().PolicyPaused)

	writePausePolicy(t, rep, snapshot.SourceInfo{Host: src.Host, UserName: src.UserName}, &policy.Policy{Paused: true})
	fresh := env.LocalPathSourceInfo(t.TempDir())
	require.Equal(t, serverapi.ErrorBackupsPaused, create(fresh.Path, true).apiErrorCode)
	_, err := policy.GetDefinedPolicy(ctx, rep, fresh)
	require.ErrorIs(t, err, policy.ErrPolicyNotFound)
	require.Nil(t, create(fresh.Path, false))
	require.True(t, s.snapshotAllSourceManagers()[fresh].Status().PolicyPaused)
	defined, err := policy.GetDefinedPolicy(ctx, rep, fresh)
	require.NoError(t, err)
	require.False(t, defined.Paused)
}

func TestSourcePolicyPauseBeforeUpload(t *testing.T) {
	ctx, env, src := setupPauseSource(t, true)
	s := newPauseServer(t, pauseOff, env.ConfigFile())
	require.NoError(t, s.SetRepository(ctx, env.Repository))
	sm := s.snapshotAllSourceManagers()[src]
	host := snapshot.SourceInfo{Host: src.Host}
	writePausePolicy(t, env.Repository, host, &policy.Policy{Paused: true})

	// Simulate a hold received by the writer before the source list refresh.
	require.True(t, sm.requestSnapshot(ctx))
	require.Eventually(t, func() bool {
		st := sm.Status()

		return st.PolicyPaused && st.LastSnapshotTask != nil && st.LastSnapshotTask.Status == uitask.StatusCanceled
	}, 10*time.Second, 5*time.Millisecond)
	require.Nil(t, sm.Status().LastBackupOutcome)
	require.Nil(t, sm.Status().LastSnapshot)
	require.FileExists(t, sm.resumeMarker())
	s.setBackupPause(ctx, backupPauseChange{Mode: pauseAll, Sequence: 1})
	writePausePolicy(t, env.Repository, host, &policy.Policy{})
	s.Refresh()
	require.False(t, sm.Status().PolicyPaused)
	require.Equal(t, "PAUSED", sm.Status().Status)
	s.setBackupPause(ctx, backupPauseChange{Mode: pauseOff, Sequence: 2})
	waitForSnapshot(t, sm)
	require.NoFileExists(t, sm.resumeMarker())
}

func TestSourcePolicyPauseRunningAndQueuedSurviveRestart(t *testing.T) {
	ctx, env, src := setupPauseSource(t, true)
	other := env.LocalPathSourceInfo(t.TempDir())
	writePausePolicy(t, env.Repository, other, &policy.Policy{
		SchedulingPolicy: policy.SchedulingPolicy{Manual: policy.NewOptionalBool(true)},
	})
	cfg := env.ConfigFile()
	s := newPauseServer(t, pauseOff, cfg)
	rep := &blockedBackupRepository{Repository: env.Repository, started: make(chan struct{}), release: make(chan struct{})}
	require.NoError(t, s.SetRepository(ctx, rep))
	unblock := sync.OnceFunc(func() { close(rep.release) })
	defer unblock()
	managers := s.snapshotAllSourceManagers()
	active, waiting := managers[src], managers[other]
	require.True(t, active.requestSnapshot(ctx))
	select {
	case <-rep.started:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot never started")
	}
	require.True(t, waiting.requestSnapshot(ctx))
	require.Eventually(t, func() bool {
		return waiting.Status().Status == "PENDING"
	}, 5*time.Second, 5*time.Millisecond)

	host := snapshot.SourceInfo{Host: src.Host}
	writePausePolicy(t, env.Repository, host, &policy.Policy{Paused: true})
	s.Refresh()
	unblock()
	for _, sm := range managers {
		require.True(t, sm.Status().PolicyPaused)
		require.FileExists(t, sm.resumeMarker())
	}
	require.Eventually(t, func() bool {
		last := active.Status().LastSnapshotTask

		return last != nil && last.Status == uitask.StatusCanceled
	}, 10*time.Second, 5*time.Millisecond)
	require.Nil(t, waiting.Status().LastSnapshotTask)
	require.Nil(t, active.Status().LastBackupOutcome)

	require.NoError(t, s.SetRepository(ctx, nil))
	reopened, err := repo.Open(ctx, cfg, env.Password, &repo.Options{})
	require.NoError(t, err)
	next := newPauseServer(t, pauseOff, cfg)
	require.NoError(t, next.SetRepository(ctx, &struct{ repo.Repository }{reopened}))
	retries := next.snapshotAllSourceManagers()
	require.Len(t, retries, 2)
	for _, sm := range retries {
		require.True(t, sm.Status().PolicyPaused)
		require.Nil(t, sm.Status().LastBackupOutcome)
		require.Empty(t, sm.snapshotRequests)
	}

	writePausePolicy(t, reopened, host, &policy.Policy{})
	next.Refresh()
	for _, sm := range retries {
		waitForSnapshot(t, sm)
		require.NoFileExists(t, sm.resumeMarker())
	}
}
