package httpapi

import (
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func registerHACreation(protected *http.ServeMux, s hapreflight.Reservations) {
	var active sync.Map
	protected.HandleFunc("POST /api/ha/allocations/{id}/create", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		var req struct {
			Slug    string `json:"slug"`
			Confirm string `json:"confirm"`
		}
		content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
		if !reservationID.MatchString(id) || err != nil || content != "application/json" || r.URL.RawQuery != "" || json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)) != nil || !contracts.ValidServerSlug(req.Slug) || req.Confirm != "CREATE "+req.Slug {
			writeError(w, 400, "INVALID_HA_REQUEST", "Confirm private cluster creation with CREATE followed by the exact server slug.")
			return
		}
		if _, busy := active.LoadOrStore(id, true); busy {
			writeError(w, 409, "HA_CREATION_BUSY", "Cluster creation is already running for this allocation.")
			return
		}
		defer active.Delete(id)
		step, err := s.CreatePrivateCluster(r.Context(), id, req.Slug)
		switch {
		case err == nil:
			writeJSON(w, 200, map[string]string{"serverId": id, "slug": req.Slug, "state": "private-ready"})
		case errors.Is(err, store.ErrNotFound) && step == "allocation":
			writeError(w, 404, "HA_ALLOCATION_NOT_FOUND", "Allocation not found. Refresh the list.")
		case errors.Is(err, store.ErrHAConflict), errors.Is(err, hapreflight.ErrAllocationChanged):
			writeError(w, 409, "HA_CREATION_CONFLICT", "Cluster creation paused at "+step+". Review the allocation, service placement and existing runs before retrying.")
		default:
			writeError(w, 503, "HA_CREATION_INCOMPLETE", "Cluster creation could not confirm "+step+". Refresh the deployment and retry with the same slug after checking the Agents.")
		}
	})
}
