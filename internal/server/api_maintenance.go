package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/serverapi"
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

func (s *Server) handleMaintenance(ctx context.Context, rc requestContext) (any, *apiError) {
	s.serverMutex.RLock()
	defer s.serverMutex.RUnlock()
	m := s.maint
	if s.rep != rc.rep || m == nil || m.vault == nil {
		return nil, accessDeniedError()
	}
	switch rc.req.Method {
	case http.MethodPut:
		var change vaultmaintenance.Change
		if err := json.Unmarshal(rc.body, &change); err != nil {
			return nil, unableToDecodeRequest(err)
		}
		if err := m.vault.Update(ctx, change); err != nil {
			return nil, maintenanceError(err)
		}
		m.refresh(ctx, true)
		m.vault.RequestCheck()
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
			m.refresh(ctx, true)
		}
		status, err := m.vault.Status(ctx)
		if err != nil {
			return nil, maintenanceError(err)
		}
		return status, nil
	}
}
