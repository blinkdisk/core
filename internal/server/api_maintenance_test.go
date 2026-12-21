package server

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/internal/vaultmaintenance"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/restore"
	"github.com/kopia/kopia/snapshot/snapshotfs"
)

func TestMaintenanceEligibilityRequiresCompletedLocalBackup(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	dr := env.Repository.(repo.DirectRepository)
	m := vaultmaintenance.New(dr, "vlt_test", "")
	local := env.LocalPathSourceInfo("/documents")
	sm := &sourceManager{src: local, rep: dr, vaultMaintenance: m}
	eligible := func(m *vaultmaintenance.Manager) bool {
		st, err := m.Status(ctx)
		require.NoError(t, err)
		return st.Eligible
	}
	now := dr.Time()
	task := uitask.Info{StartTime: now, EndTime: &now}
	complete := &snapshot.Manifest{RootEntry: &snapshot.DirEntry{}}
	for _, status := range []uitask.Status{uitask.StatusFailed, uitask.StatusCanceled, uitask.StatusRunning} {
		task.Status = status
		sm.recordBackupOutcome(ctx, task, complete)
		require.False(t, eligible(m))
	}
	task.Status = uitask.StatusSuccess
	for _, manifest := range []*snapshot.Manifest{
		{},
		{RootEntry: &snapshot.DirEntry{}, IncompleteReason: "canceled"},
		{RootEntry: &snapshot.DirEntry{}, Stats: snapshot.Stats{ErrorCount: 1}},
	} {
		sm.recordBackupOutcome(ctx, task, manifest)
		require.False(t, eligible(m))
	}
	sm.src.Host = "another-host"
	sm.recordBackupOutcome(ctx, task, complete)
	require.False(t, eligible(m))
	sm.src = local
	sm.src.UserName = "another-user"
	sm.recordBackupOutcome(ctx, task, complete)
	require.False(t, eligible(m))
	sm.src = local
	sm.recordBackupOutcome(ctx, task, complete)
	require.True(t, eligible(m))
	require.True(t, eligible(vaultmaintenance.New(dr, "vlt_test", "")))
}

func TestIncompleteRestoreReportsMissingContentEvenWhenIgnored(t *testing.T) {
	const id = "vlt_restore_only_computer"
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant, repotesting.Options{
		NewRepositoryOptions: func(o *repo.NewRepositoryOptions) { o.UniqueID = []byte(id) },
	})
	dr := env.Repository.(repo.DirectRepository)
	stamp := fs.UTCTimestampFromTime(dr.Time())
	oid, err := object.ParseID("6512345678901234567890123456789065123456789012345678901234567890")
	require.NoError(t, err)
	var b snapshotfs.DirManifestBuilder
	b.AddEntry(&snapshot.DirEntry{Name: "missing.txt", Type: snapshot.EntryTypeFile, FileSize: 16, ModTime: stamp, ObjectID: oid})
	dir := b.Build(stamp, "")
	var root object.ID
	require.NoError(t, repo.WriteSession(ctx, dr, repo.WriteSessionOptions{}, func(ctx context.Context, w repo.RepositoryWriter) error {
		var err error
		root, err = snapshotfs.WriteDirManifest(ctx, w, "folder", dir, "")
		if err != nil {
			return err
		}
		_, err = snapshot.SaveSnapshot(ctx, w, &snapshot.Manifest{
			Source: env.LocalPathSourceInfo("/folder"), StartTime: stamp, EndTime: stamp,
			RootEntry: &snapshot.DirEntry{Name: "folder", Type: snapshot.EntryTypeDirectory, ObjectID: root, DirSummary: dir.Summary},
		})
		return err
	}))
	srv := newPauseServer(t, pauseOff, env.ConfigFile())
	srv.options.VaultID = id
	srv.options.DisableCSRFTokenChecks = true
	rep, err := repo.Open(ctx, env.ConfigFile(), env.Password, &repo.Options{})
	require.NoError(t, err)
	require.NoError(t, srv.SetRepository(ctx, rep))
	router := mux.NewRouter()
	srv.SetupHTMLUIAPIHandlers(router)
	data, err := json.Marshal(serverapi.RestoreRequest{
		Root: root.String(), ZipFile: filepath.Join(t.TempDir(), "partial.zip"),
		Options: restore.Options{IgnoreErrors: true, RestoreDirEntryAtDepth: math.MaxInt32},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/restore", bytes.NewReader(data))
	req.SetBasicAuth("ui", "test")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var task uitask.Info
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &task))
	info, ok := srv.taskmgr.WaitForTask(ctx, task.TaskID, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, uitask.StatusSuccess, info.Status, info.ErrorMessage)
	st, err := srv.getMaintenance(rep).vault.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, uitask.SimpleCounter(1), info.Counters["Ignored Errors"])
	require.Equal(t, "index", st.Issue, "logs: %s", srv.taskmgr.TaskLog(task.TaskID))
	require.False(t, st.Eligible)
	waitForRestoreWarning(t, dr)
}

func waitForRestoreWarning(t *testing.T, dr repo.DirectRepository) {
	t.Helper()
	require.Eventually(t, func() bool {
		warnings, err := blob.ListAllBlobs(t.Context(), dr.BlobReader(), "blinkdisk-maintenance-index-warning")
		return err == nil && len(warnings) > 0
	}, 5*time.Second, 25*time.Millisecond)
}

func TestSingleFileRestoreSharesMissingPack(t *testing.T) {
	const id = "vlt_single_file_restore"
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant, repotesting.Options{
		NewRepositoryOptions: func(o *repo.NewRepositoryOptions) { o.UniqueID = []byte(id) },
	})
	w := env.RepositoryWriter
	data := []byte("a file whose data pack is later lost")
	writeObject := func(data []byte) object.ID {
		t.Helper()
		obj := w.NewObjectWriter(ctx, object.WriterOptions{})
		defer obj.Close()
		_, err := obj.Write(data)
		require.NoError(t, err)
		oid, err := obj.Result()
		require.NoError(t, err)
		require.NoError(t, w.Flush(ctx))
		return oid
	}
	oid := writeObject(data)
	start := writeObject([]byte("first part"))
	joined, err := w.ConcatenateObjects(ctx, []object.ID{start, oid}, repo.ConcatenateOptions{})
	require.NoError(t, err)
	require.NoError(t, w.Flush(ctx))
	ids, err := w.VerifyObject(ctx, oid)
	require.NoError(t, err)
	info, err := w.ContentInfo(ctx, ids[0])
	require.NoError(t, err)
	require.NoError(t, w.BlobStorage().DeleteBlob(ctx, info.PackBlobID))
	srv := newPauseServer(t, pauseOff, env.ConfigFile())
	srv.options.VaultID = id
	rep, err := repo.Open(ctx, env.ConfigFile(), env.Password, &repo.Options{})
	require.NoError(t, err)
	require.NoError(t, srv.SetRepository(ctx, rep))
	router := mux.NewRouter()
	srv.SetupHTMLUIAPIHandlers(router)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/objects/"+path, nil)
		req.SetBasicAuth("ui", "test")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	require.Equal(t, http.StatusBadRequest, get("invalid").Code)
	require.Equal(t, http.StatusNotFound, get("6512345678901234567890123456789065123456789012345678901234567890").Code)
	vm := srv.getMaintenance(rep).vault
	before, err := vm.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, before.Issue)
	// Opening the indirect object succeeds. Its second chunk fails inside ServeContent.
	rec := get(joined.String() + "?fname=test.txt")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Less(t, rec.Body.Len(), len("first part")+len(data))
	waitForRestoreWarning(t, w)
	// A direct object fails during OpenObject, before a reader exists.
	require.Equal(t, http.StatusInternalServerError, get(oid.String()+"?fname=link").Code)
	st, err := vm.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "index", st.Issue)
	require.False(t, st.Eligible)
}

func TestVaultMaintenanceAPI(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	srv := newPauseServer(t, pauseOff, env.ConfigFile())
	srv.options.VaultID = "vlt_test"
	srv.options.DisableCSRFTokenChecks = true
	rep, err := repo.Open(ctx, env.ConfigFile(), env.Password, &repo.Options{})
	require.NoError(t, err)
	require.NoError(t, srv.SetRepository(ctx, rep))
	router := mux.NewRouter()
	srv.SetupHTMLUIAPIHandlers(router)
	call := func(method, suffix string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		req := httptest.NewRequest(method, "/api/v1/repo/maintenance"+suffix, bytes.NewReader(data))
		req.SetBasicAuth("ui", "test")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	status := func() vaultmaintenance.Status {
		t.Helper()
		rec := call(http.MethodGet, "", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var st vaultmaintenance.Status
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
		return st
	}
	st := status()
	require.Equal(t, vaultmaintenance.External, st.Mode)
	srv.getMaintenance(rep).vault.ReportMissingReference(ctx)
	require.Equal(t, "index", status().Issue)
	verify := call(http.MethodPost, "/verify", nil)
	require.Equal(t, http.StatusOK, verify.Code, verify.Body.String())
	var check struct {
		TaskID string `json:"taskId"`
	}
	require.NoError(t, json.Unmarshal(verify.Body.Bytes(), &check))
	info, ok := srv.taskmgr.WaitForTask(ctx, check.TaskID, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, uitask.StatusSuccess, info.Status, info.ErrorMessage)
	require.NotEqual(t, "index", status().Issue)
	require.Equal(t, vaultmaintenance.External, status().Mode)
	res := call(http.MethodPost, "/run", nil)
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Contains(t, res.Body.String(), "MAINTENANCE_OWNER")
	optIn := vaultmaintenance.Change{Import: true, Mode: vaultmaintenance.Automatic}
	res = call(http.MethodPut, "", optIn)
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Equal(t, vaultmaintenance.External, status().Mode)
	optIn.Confirm = true
	res = call(http.MethodPut, "", optIn)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	st = status()
	require.Equal(t, vaultmaintenance.Automatic, st.Mode)
	require.False(t, st.ThisComputer, "opt-in alone is not proof of a local backup")
	change := vaultmaintenance.Change{Mode: vaultmaintenance.Manual, DeviceID: st.LocalID, Confirm: true, Revision: st.Revision,
		Quick: &vaultmaintenance.Cycle{Enabled: false, Seconds: 3600}, Full: &vaultmaintenance.Cycle{Enabled: false, Seconds: 86400}}
	res = call(http.MethodPut, "", change)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.True(t, status().ThisComputer)
	res = call(http.MethodPut, "", optIn)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Equal(t, vaultmaintenance.Manual, status().Mode, "re-import must preserve a fixed assignment")
	res = call(http.MethodPut, "", change)
	require.Contains(t, res.Body.String(), "MAINTENANCE_CHANGED")
	res = call(http.MethodPost, "/run", nil)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Eventually(t, func() bool {
		st := status()
		return !st.Running && !st.LastFull.IsZero()
	}, 10*time.Second, 50*time.Millisecond)
	require.False(t, status().Full.Enabled, "a one-time run must not enable scheduled maintenance")
}

type slowMaintenanceCheck struct {
	repo.DirectRepository
	block   atomic.Bool
	started chan struct{}
	release chan struct{}
}

func (r *slowMaintenanceCheck) FindManifests(ctx context.Context, labels map[string]string) ([]*manifest.EntryMetadata, error) {
	if labels["type"] == snapshot.ManifestType && r.block.CompareAndSwap(true, false) {
		close(r.started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.release:
		}
	}
	return r.DirectRepository.FindManifests(ctx, labels)
}

func TestMaintenanceRequestDoesNotBlockServer(t *testing.T) {
	for _, path := range []string{"disconnect", "client-canceled", "background"} {
		t.Run(path, func(t *testing.T) {
			ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
			srv := newPauseServer(t, pauseOff, env.ConfigFile())
			srv.options.VaultID = "vlt_test"
			srv.options.DisableCSRFTokenChecks = true
			rep, err := repo.Open(ctx, env.ConfigFile(), env.Password, &repo.Options{})
			require.NoError(t, err)
			dr := &slowMaintenanceCheck{DirectRepository: rep.(repo.DirectRepository), started: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(dr.release) })
			defer release()
			require.NoError(t, srv.SetRepository(ctx, dr))
			router := mux.NewRouter()
			srv.SetupHTMLUIAPIHandlers(router)
			vm := srv.getMaintenance(dr).vault
			st, err := vm.Status(ctx)
			require.NoError(t, err)
			vm.RequireVerification()
			dr.block.Store(true)
			body, err := json.Marshal(vaultmaintenance.Change{Mode: vaultmaintenance.Manual, Revision: st.Revision, DeviceID: st.LocalID, Confirm: true})
			require.NoError(t, err)
			endpoint := "/api/v1/repo/maintenance"
			if path != "client-canceled" {
				endpoint += "?async=true"
			}
			client, cancel := context.WithCancel(ctx)
			defer cancel()
			req := httptest.NewRequestWithContext(client, http.MethodPut, endpoint, bytes.NewReader(body))
			req.SetBasicAuth("ui", "test")
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				router.ServeHTTP(rec, req)
			}()
			select {
			case <-dr.started:
			case <-time.After(5 * time.Second):
				t.Fatal("snapshot check did not start")
			}
			require.Eventually(t, func() bool {
				if !srv.serverMutex.TryLock() {
					return false
				}
				srv.serverMutex.Unlock()
				return true
			}, time.Second, time.Millisecond, "a slow snapshot check must not hold up unrelated API requests")
			get := httptest.NewRequest(http.MethodGet, "/api/v1/repo/status", nil)
			get.SetBasicAuth("ui", "test")
			other := httptest.NewRecorder()
			router.ServeHTTP(other, get)
			require.Equal(t, http.StatusOK, other.Code)
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("request did not finish during a pending check")
			}
			if path == "client-canceled" {
				require.NotEqual(t, http.StatusOK, rec.Code)
				st, err = vm.Status(ctx)
				require.NoError(t, err)
				require.Equal(t, vaultmaintenance.External, st.Mode)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var task struct {
				ID string `json:"taskId"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &task))
			require.NotEmpty(t, task.ID)
			info, ok := srv.taskmgr.GetTask(task.ID)
			require.True(t, ok)
			require.Equal(t, uitask.StatusRunning, info.Status)
			if path == "disconnect" {
				stopped := make(chan error, 1)
				go func() { stopped <- srv.SetRepository(ctx, nil) }()
				select {
				case err := <-stopped:
					require.NoError(t, err)
				case <-time.After(3 * time.Second):
					t.Fatal("disconnect did not cancel the pending check")
				}
				info, ok = srv.taskmgr.GetTask(task.ID)
				require.True(t, ok)
				require.Equal(t, uitask.StatusFailed, info.Status)
				require.Equal(t, "INTERNAL", info.ErrorMessage)
				return
			}
			release()
			info, ok = srv.taskmgr.WaitForTask(ctx, task.ID, 5*time.Second)
			require.True(t, ok)
			require.Equal(t, uitask.StatusSuccess, info.Status, info.ErrorMessage)
			st, err = vm.Status(ctx)
			require.NoError(t, err)
			require.Equal(t, vaultmaintenance.Manual, st.Mode)
			require.True(t, st.ThisComputer)
		})
	}
}
