package httpapi

import (
	"errors"
	"net/http"

	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func writeDeploymentError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, store.ErrBackupBusy):
		writeError(w, http.StatusConflict, "BACKUP_BUSY", "Wait for the database backup to finish")
	case errors.Is(err, store.ErrNodeUnavailable):
		writeError(w, http.StatusServiceUnavailable, "NODE_UNAVAILABLE", "Target node unavailable")
	case errors.Is(err, contracts.ErrDeploymentUnavailable):
		writeError(w, http.StatusUnprocessableEntity, "DEPLOYMENT_UNAVAILABLE", "This server deployment is not available on this Manager")
	case errors.Is(err, contracts.ErrInvalidDeploymentMode):
		writeError(w, http.StatusUnprocessableEntity, "INVALID_DEPLOYMENT_MODE", "Deployment mode is invalid")
	default:
		return false
	}
	return true
}

// Check the stored target before accepting an upload or invoking an executor.
func getStandaloneProject(w http.ResponseWriter, r *http.Request, projects *project.Service) (contracts.Project, bool) {
	p, err := projects.Get(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "PROJECT_NOT_FOUND", "Server was not found")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "PROJECT_GET_FAILED", "Unable to read server")
	default:
		ctx, _, routeErr := projects.Resolve(r.Context(), p)
		if routeErr != nil {
			if !writeDeploymentError(w, routeErr) {
				writeError(w, http.StatusServiceUnavailable, "DEPLOYMENT_UNAVAILABLE", "Server target unavailable")
			}
			return contracts.Project{}, false
		}
		*r = *r.WithContext(ctx)
		return p, true
	}
	return contracts.Project{}, false
}
