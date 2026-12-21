package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/internal/vaultmaintenance"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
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
	res := call(http.MethodPost, "/run", nil)
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Contains(t, res.Body.String(), "MAINTENANCE_OWNER")
	change := vaultmaintenance.Change{Mode: vaultmaintenance.Manual, DeviceID: st.LocalID, Confirm: true, Revision: st.Revision,
		Quick: &vaultmaintenance.Cycle{Enabled: false, Seconds: 3600}, Full: &vaultmaintenance.Cycle{Enabled: false, Seconds: 86400}}
	res = call(http.MethodPut, "", change)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.True(t, status().ThisComputer)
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
