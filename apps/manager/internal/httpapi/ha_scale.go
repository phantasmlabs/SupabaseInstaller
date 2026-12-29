package httpapi

import (
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/internal/haedge"
)

func registerHAScale(mux *http.ServeMux, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	const path = "/api/ha/servers/{id}/scale-batch"
	handle := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		invalid := func() {
			writeError(w, 400, "HA_SCALE_INVALID", "Review all local gateway IDs, edge count and replica targets.")
		}
		if !reservationID.MatchString(id) || r.URL.RawQuery != "" {
			invalid()
			return
		}
		if r.Method == http.MethodGet {
			if !empty(w, r) {
				return
			}
			pending, err := s.PendingScaleBatch(r.Context(), id)
			if err != nil {
				writeHAError(w, err)
				return
			}
			count := 0
			second := os.Getenv("HA_EDGE_SECOND_DIR")
			if haedge.Configured(os.Getenv("HA_EDGE_DIR"), second, id) {
				count = 1
				if second != "" {
					count++
				}
			}
			writeJSON(w, 200, map[string]any{"edgeCount": count, "pending": pending})
			return
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
		var b hapreflight.ScaleBatch
		if err != nil || e != nil || media != "application/json" || json.Unmarshal(raw, &b, json.RejectUnknownMembers(true)) != nil {
			invalid()
			return
		}
		err = s.RunScaleBatch(r.Context(), id, b)
		switch {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, hapreflight.ErrInvalid):
			invalid()
		case errors.Is(err, hapreflight.ErrRolloutEdge):
			writeError(w, 409, "HA_SCALE_EDGE", "Check managed edge isolation and keep the affected seat drained.")
		case errors.Is(err, hapreflight.ErrRolloutCapacity):
			writeError(w, 409, "HA_SCALE_CAPACITY", "Remaining replicas cannot meet the service minimum during drain.")
		default:
			writeError(w, 409, "HA_SCALE_INCOMPLETE", "Refresh the batch and gateway state before retrying. A seat may remain isolated.")
		}
	}
	mux.HandleFunc("GET "+path, handle)
	mux.HandleFunc("POST "+path, handle)
}
