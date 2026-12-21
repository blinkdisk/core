package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/upload"
)

func newPauseServer(t *testing.T, mode, config string) *Server {
	t.Helper()

	s, err := New(t.Context(), &Options{
		ConfigFile:        config,
		PasswordPersist:   passwordpersist.File(),
		Authorizer:        auth.LegacyAuthorizer(),
		RefreshInterval:   time.Hour,
		BackupPause:       mode,
		ServerControlUser: "control",
		UIUser:            "ui",
		Authenticator: auth.CombineAuthenticators(
			auth.AuthenticateSingleUser("control", "test"),
			auth.AuthenticateSingleUser("ui", "test"),
		),
	})
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, s.SetRepository(context.Background(), nil)) })

	return s
}

func TestBackupPauseControlBeforeConnect(t *testing.T) {
	s := newPauseServer(t, "", "")
	router := mux.NewRouter()
	s.SetupControlAPIHandlers(router)

	post := func(user, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/control/backup-pause", strings.NewReader(body))
		req.SetBasicAuth(user, "test")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		return rec
	}

	require.Equal(t, pauseOff, s.backupPause)
	require.Equal(t, http.StatusForbidden, post("ui", `{"mode":"all","sequence":1}`).Code)
	require.Equal(t, pauseOff, s.backupPause)
	for _, step := range []struct{ sent, applied string }{
		// Resume arrives before a timed-out pause. The no-op resume still wins.
		{`{"mode":"off","sequence":2}`, `{"mode":"off","sequence":2}`},
		{`{"mode":"all","sequence":1}`, `{"mode":"off","sequence":2}`},
		{`{"mode":"scheduled","sequence":3}`, `{"mode":"scheduled","sequence":3}`},
		{`{"mode":"all","sequence":5}`, `{"mode":"all","sequence":5}`},
		{`{"mode":"off","sequence":4}`, `{"mode":"all","sequence":5}`},
		{`{"mode":"off","sequence":5}`, `{"mode":"all","sequence":5}`},
	} {
		res := post("control", step.sent)
		require.Equal(t, http.StatusOK, res.Code)
		require.JSONEq(t, step.applied, res.Body.String())
	}

	for _, bad := range []string{"", "{}", "null", `{"mode":"other","sequence":6}`, `{"mode":"off"}`, `{"mode":"off","sequence":0}`} {
		require.Equal(t, http.StatusBadRequest, post("control", bad).Code)
		require.True(t, s.backupsPaused())
	}

	rc := requestContext{srv: s, body: []byte(`{"path":"unused","policy":{},"createSnapshot":true}`)}
	_, uploadErr := handleUpload(t.Context(), rc)
	require.Equal(t, serverapi.ErrorBackupsPaused, uploadErr.apiErrorCode)
	_, createErr := handleSourcesCreate(t.Context(), rc)
	require.Equal(t, serverapi.ErrorBackupsPaused, createErr.apiErrorCode)
}

func setupPauseSource(t *testing.T, manual bool) (context.Context, *repotesting.Environment, snapshot.SourceInfo) {
	t.Helper()

	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	src := env.LocalPathSourceInfo(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(src.Path, "test"), []byte("hello"), 0o600))
	schedule := policy.SchedulingPolicy{IntervalSeconds: 86400}
	if manual {
		schedule = policy.SchedulingPolicy{Manual: policy.NewOptionalBool(true)}
	}

	require.NoError(t, repo.WriteSession(ctx, env.Repository, repo.WriteSessionOptions{Purpose: "test policy"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return policy.SetPolicy(ctx, w, src, &policy.Policy{SchedulingPolicy: schedule})
	}))

	return ctx, env, src
}

func waitForSnapshot(t *testing.T, sm *sourceManager) {
	t.Helper()

	require.Eventually(t, func() bool {
		status := sm.Status()

		return status.Status == "IDLE" && status.LastBackupOutcome != nil &&
			status.LastBackupOutcome.Status == "SUCCESS" && status.LastSnapshot != nil
	}, 10*time.Second, 5*time.Millisecond)
}

func TestBackupPauseScheduledCatchesUp(t *testing.T) {
	ctx, env, src := setupPauseSource(t, false)
	s := newPauseServer(t, pauseScheduled, env.ConfigFile())
	require.NoError(t, s.SetRepository(ctx, env.Repository))

	sm := s.snapshotAllSourceManagers()[src]
	require.NotNil(t, sm)
	due, ok := sm.getNextSnapshotTime()
	require.True(t, ok)
	require.False(t, due.After(clock.Now()))
	for _, item := range s.getSchedulerItems(ctx, clock.Now()) {
		require.NotContains(t, item.Description, "snapshot ")
	}

	// Simulate an already-fired scheduler callback while the hold is in force.
	sm.scheduleAutomaticSnapshot()
	require.Empty(t, sm.snapshotRequests)
	require.Nil(t, sm.Status().LastSnapshotTask)
	s.setBackupPause(ctx, backupPauseChange{Mode: pauseOff, Sequence: 1})
	s.setBackupPause(ctx, backupPauseChange{Mode: pauseOff, Sequence: 2})
	waitForSnapshot(t, sm)

	// A stale callback after release cannot enqueue a second backup.
	sm.scheduleAutomaticSnapshot()
	next, ok := sm.getNextSnapshotTime()
	require.True(t, ok)
	require.True(t, next.After(clock.Now()))
}

func TestBackupPauseFixedTimeRefresh(t *testing.T) {
	due := clock.Now().Add(-time.Hour)
	schedule := policy.SchedulingPolicy{
		TimesOfDay: []policy.TimeOfDay{{Hour: due.Hour()}},
		RunMissed:  policy.NewOptionalBool(false),
	}
	sm := &sourceManager{pol: schedule, nextSnapshotTime: &due, backupPause: pauseScheduled}
	sm.sourceMutex.Lock()
	defer sm.sourceMutex.Unlock()

	sm.refreshScheduleLocked(schedule)
	require.Equal(t, &due, sm.nextSnapshotTime)

	sm.queued = automaticSnapshot
	sm.refreshScheduleLocked(policy.SchedulingPolicy{Manual: policy.NewOptionalBool(true)})
	require.Nil(t, sm.nextSnapshotTime)
	require.Equal(t, noSnapshot, sm.queued)
}

func TestBackupPauseActiveUpload(t *testing.T) {
	for _, action := range []string{"pause", "cancel", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			s := newPauseServer(t, pauseOff, "")
			sm := &sourceManager{
				server: s, queued: manualSnapshot, closed: make(chan struct{}),
				lastBackupOutcome: &serverapi.SourceBackupOutcome{ID: "previous"},
			}
			u := &upload.Uploader{}
			ctx := t.Context()
			err := s.taskmgr.Run(ctx, "Snapshot", "Test", func(ctx context.Context, ctrl uitask.Controller) error {
				require.True(t, sm.beginSnapshot(ctx, ctrl.CurrentTaskID()))
				sm.setUploader(u)
				sm.setBackupPause(ctx, pauseScheduled)
				require.False(t, u.IsCanceled())

				switch action {
				case "pause":
					sm.setBackupPause(ctx, pauseAll)
				case "cancel":
					sm.cancel(ctx)
				case "shutdown":
					sm.stop(ctx)
				}

				require.True(t, u.IsCanceled())
				require.True(t, sm.endSnapshot())

				return context.Canceled
			})
			require.ErrorIs(t, err, context.Canceled)
			sm.finishSnapshotTask(ctx, &snapshot.Manifest{})
			sm.setStatus("IDLE")
			status := sm.Status()
			require.Equal(t, uitask.StatusCanceled, status.LastSnapshotTask.Status)
			require.Equal(t, "previous", status.LastBackupOutcome.ID)
			require.Equal(t, action == "pause", sm.resumePending)
		})
	}
}

func TestBackupPauseWaitingForSlot(t *testing.T) {
	ctx, env, src := setupPauseSource(t, true)
	s := newPauseServer(t, pauseOff, env.ConfigFile())
	require.NoError(t, s.SetRepository(ctx, env.Repository))

	sm := s.snapshotAllSourceManagers()[src]
	require.True(t, s.beginUpload(ctx, src))
	slotHeld := true
	defer func() {
		if slotHeld {
			s.endUpload(ctx, src, nil)
		}
	}()

	sm.setNextSnapshotTime(clock.Now())
	sm.scheduleAutomaticSnapshot()
	require.Eventually(t, func() bool { return sm.Status().Status == "PENDING" }, 5*time.Second, 5*time.Millisecond)
	s.setBackupPause(ctx, backupPauseChange{Mode: pauseScheduled, Sequence: 1})
	s.endUpload(ctx, src, nil)
	slotHeld = false

	require.Eventually(t, func() bool {
		sm.sourceMutex.RLock()
		defer sm.sourceMutex.RUnlock()

		return sm.state == "IDLE" && sm.queued == automaticSnapshot
	}, 5*time.Second, 5*time.Millisecond)
	require.Nil(t, sm.Status().LastSnapshotTask)
	require.Nil(t, sm.Status().LastBackupOutcome)

	// Manual work must override a held automatic request, with no duplicate.
	rc := requestContext{srv: s, req: httptest.NewRequest(http.MethodPost, "/api/v1/sources/upload", nil)}
	_, apiErr := handleUpload(ctx, rc)
	require.Nil(t, apiErr)
	waitForSnapshot(t, sm)
	s.setBackupPause(ctx, backupPauseChange{Mode: pauseOff, Sequence: 2})
	require.Empty(t, sm.snapshotRequests)
}

// Block just before the uploader is instantiated to force a pause during
// task startup rather than relying on a large file and machine speed.
type blockedBackupRepository struct {
	repo.Repository
	started chan struct{}
	release chan struct{}
}

func (r *blockedBackupRepository) NewWriter(ctx context.Context, opt repo.WriteSessionOptions) (context.Context, repo.RepositoryWriter, error) {
	if opt.Purpose == "Source Manager Uploader" {
		close(r.started)
		<-r.release
	}

	return r.Repository.NewWriter(ctx, opt)
}

func TestBackupPauseInterruptedManualSurvivesRestart(t *testing.T) {
	ctx, env, src := setupPauseSource(t, true)
	cfg := env.ConfigFile()
	s := newPauseServer(t, pauseOff, cfg)
	rep := &blockedBackupRepository{Repository: env.Repository, started: make(chan struct{}), release: make(chan struct{})}
	require.NoError(t, s.SetRepository(ctx, rep))
	sm := s.snapshotAllSourceManagers()[src]
	sm.requestSnapshot(ctx)
	select {
	case <-rep.started:
	case <-time.After(5 * time.Second):
		close(rep.release)
		t.Fatal("snapshot never started")
	}

	s.setBackupPause(ctx, backupPauseChange{Mode: pauseScheduled, Sequence: 1})
	ongoing := sm.Status()
	s.setBackupPause(ctx, backupPauseChange{Mode: pauseAll, Sequence: 2})
	close(rep.release)
	require.Equal(t, "UPLOADING", ongoing.Status)
	require.Equal(t, "RUNNING", ongoing.CurrentTaskStatus)
	require.Eventually(t, func() bool {
		st := sm.Status()

		return st.Status == "PAUSED" && st.LastSnapshotTask != nil &&
			st.LastSnapshotTask.Status == uitask.StatusCanceled
	}, 10*time.Second, 5*time.Millisecond)
	require.Nil(t, sm.Status().LastBackupOutcome)
	marker := sm.resumeMarker()
	require.FileExists(t, marker)

	// Stop without deleting the source, then reopen with a remaining hold.
	require.NoError(t, s.SetRepository(ctx, nil))
	reopened, err := repo.Open(ctx, cfg, env.Password, &repo.Options{})
	require.NoError(t, err)
	next := newPauseServer(t, pauseAll, cfg)
	require.NoError(t, next.SetRepository(ctx, &struct{ repo.Repository }{reopened}))
	retry := next.snapshotAllSourceManagers()[src]
	next.setBackupPause(ctx, backupPauseChange{Mode: pauseScheduled, Sequence: 1})
	require.Empty(t, retry.snapshotRequests)
	require.FileExists(t, marker)
	require.Nil(t, retry.Status().LastBackupOutcome)
	next.setBackupPause(ctx, backupPauseChange{Mode: pauseOff, Sequence: 2})
	waitForSnapshot(t, retry)
	require.NoFileExists(t, marker)
	require.Nil(t, retry.Status().NextSnapshotTime)
}
