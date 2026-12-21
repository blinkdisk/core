package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/internal/vaultmaintenance"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/maintenance"
)

func (s *Server) getMaintenance(rep repo.Repository) *srvMaintenance {
	s.serverMutex.RLock()
	defer s.serverMutex.RUnlock()
	if s.rep != rep {
		return nil
	}
	return s.maint
}

func maintenanceError(err error) *apiError {
	switch {
	case errors.Is(err, vaultmaintenance.ErrProfile):
		return requestError("MAINTENANCE_PROFILE", err.Error())
	case errors.Is(err, vaultmaintenance.ErrIndex):
		return requestError("MAINTENANCE_INDEX", err.Error())
	case errors.Is(err, vaultmaintenance.ErrClock):
		return requestError("MAINTENANCE_CLOCK", err.Error())
	case errors.Is(err, blob.ErrStorageFull):
		return requestError("STORAGE_FULL", "maintenance needs free space")
	case errors.Is(err, bdc.ErrUnverifiedListing):
		return requestError("CLOUD_LISTING_UNVERIFIED", "unable to verify CloudBlink listing")
	case errors.Is(err, vaultmaintenance.ErrBusy):
		return requestError("MAINTENANCE_BUSY", err.Error())
	case errors.Is(err, vaultmaintenance.ErrConflict):
		return requestError("MAINTENANCE_CHANGED", err.Error())
	case errors.Is(err, vaultmaintenance.ErrOwner):
		return requestError("MAINTENANCE_OWNER", err.Error())
	case errors.Is(err, vaultmaintenance.ErrInvalid), errors.Is(err, vaultmaintenance.ErrConfirm):
		return requestError(serverapi.ErrorMalformedRequest, err.Error())
	default:
		return internalServerError(errors.New("unable to access vault maintenance"))
	}
}

// Register the request while SetRepository cannot start waiting for it.
// Storage I/O and snapshot checks must never hold the server-wide lock.
func (s *Server) beginMaintenanceRequest(rep repo.Repository) *srvMaintenance {
	s.serverMutex.RLock()
	defer s.serverMutex.RUnlock()
	m := s.maint
	if s.rep != rep || m == nil || m.vault == nil {
		return nil
	}
	m.wg.Add(1)
	return m
}

func (m *srvMaintenance) update(ctx context.Context, change vaultmaintenance.Change) error {
	if err := m.vault.Update(ctx, change); err != nil {
		return err
	}
	m.vault.RequestCheck()
	return nil
}

// A large vault check can take longer than the desktop's HTTP timeout.
// Report the result through the existing task API.
func (s *Server) startMaintenanceTask(m *srvMaintenance, description string, run func(context.Context) error) string {
	id := make(chan string, 1)
	m.wg.Go(func() {
		_ = s.taskmgr.Run(m.lifetime, "Maintenance", description, func(ctx context.Context, ctrl uitask.Controller) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			ctrl.OnCancel(cancel)
			id <- ctrl.CurrentTaskID()
			if err := run(ctx); err != nil {
				// Task errors are shown to users. Omit storage paths and credentials.
				return errors.New(string(maintenanceError(err).apiErrorCode))
			}
			return nil
		})
	})
	return <-id
}

func (s *Server) handleMaintenanceVerify(_ context.Context, rc requestContext) (any, *apiError) {
	m := s.beginMaintenanceRequest(rc.rep)
	if m == nil {
		return nil, accessDeniedError()
	}
	defer m.wg.Done()
	id := s.startMaintenanceTask(m, "Verify vault", func(ctx context.Context) error {
		err := m.vault.Verify(ctx)
		m.vault.RequestCheck()
		return err
	})
	return map[string]string{"taskId": id}, nil
}

func (s *Server) handleMaintenance(ctx context.Context, rc requestContext) (any, *apiError) {
	m := s.beginMaintenanceRequest(rc.rep)
	if m == nil {
		return nil, accessDeniedError()
	}
	defer m.wg.Done()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopShutdown := context.AfterFunc(m.lifetime, cancel)
	defer stopShutdown()
	stopRequest := context.AfterFunc(rc.req.Context(), cancel)
	defer stopRequest()

	switch rc.req.Method {
	case http.MethodPut:
		var change vaultmaintenance.Change
		if err := json.Unmarshal(rc.body, &change); err != nil {
			return nil, unableToDecodeRequest(err)
		}
		if change.DeviceID != "" && rc.queryParam("async") == "true" {
			id := s.startMaintenanceTask(m, "Change maintenance computer", func(ctx context.Context) error {
				return m.update(ctx, change)
			})
			return map[string]string{"taskId": id}, nil
		}
		if err := m.update(ctx, change); err != nil {
			return nil, maintenanceError(err)
		}
		return struct{}{}, nil
	case http.MethodPost:
		if err := m.vault.BeginManual(ctx); err != nil {
			return nil, maintenanceError(err)
		}
		select {
		case m.triggerChan <- maintenance.ModeFull:
			return struct{}{}, nil
		default:
			m.vault.CancelManual()
			return nil, maintenanceError(vaultmaintenance.ErrBusy)
		}
	default:
		if rc.queryParam("refresh") == "true" {
			if err := m.vault.Refresh(ctx); err != nil {
				return nil, maintenanceError(err)
			}
			// A user opening the panel may discover a new assignment several
			// hours before the next periodic repository refresh.
			m.vault.RequestCheck()
		}
		status, err := m.vault.Status(ctx)
		if err != nil {
			return nil, maintenanceError(err)
		}
		if status.Issue == "reviewKopia" && rc.queryParam("refresh") == "true" {
			m.vault.ImportReviewed(ctx)
		}
		return status, nil
	}
}
