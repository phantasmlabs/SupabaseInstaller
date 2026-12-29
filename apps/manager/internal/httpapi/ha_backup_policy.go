package httpapi

import (
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/store"
)

func registerHABackupPolicy(mux *http.ServeMux, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	const path = "/api/ha/servers/{id}/backup-policy"
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		if !reservationID.MatchString(id) || r.URL.RawQuery != "" {
			writeError(w, 400, "INVALID_HA_REQUEST", "Supply a server ID and no query parameters.")
			return
		}
		var p store.HABackupPolicy
		var err error
		if r.Method == http.MethodPut {
			var req struct {
				SystemID string `json:"systemId"`
				Revision *int64 `json:"revision"`
				Enabled  *bool  `json:"enabled"`
				TimeUTC  string `json:"timeUTC"`
			}
			content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
			if content != "application/json" || e != nil || json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)) != nil || req.Revision == nil || req.Enabled == nil {
				writeError(w, 400, "INVALID_HA_REQUEST", "Supply systemId, revision, enabled and timeUTC.")
				return
			}
			p = store.HABackupPolicy{ServerID: id, SystemID: req.SystemID, Revision: *req.Revision, Enabled: *req.Enabled, TimeUTC: req.TimeUTC}
			if !p.Valid() {
				writeError(w, 400, "INVALID_HA_REQUEST", "Check the database identity, revision and UTC time (HH:mm).")
				return
			}
			err = s.Store.SaveHABackupPolicy(r.Context(), p)
			p.Revision++
		} else {
			if !empty(w, r) {
				return
			}
			p, err = s.Store.HABackupPolicy(r.Context(), id)
		}
		if errors.Is(err, store.ErrHAConflict) {
			writeError(w, 409, "HA_BACKUP_POLICY_CONFLICT", "Refresh the policy and confirm the database identity, running state and maintenance status.")
			return
		}
		if err != nil {
			writeError(w, 503, "HA_BACKUP_POLICY_UNAVAILABLE", "Could not confirm the backup policy. Refresh before retrying.")
			return
		}
		writeJSON(w, 200, struct {
			store.HABackupPolicy
			TimerDropIn string `json:"timerDropIn"`
			Identity    string `json:"identity"`
		}{p, "[Timer]\nOnCalendar=\nOnCalendar=*-*-* " + p.TimeUTC + ":00 UTC\n", "SYSTEM_ID=" + p.SystemID + "\n"})
	}
	mux.HandleFunc("GET "+path, handler)
	mux.HandleFunc("PUT "+path, handler)
}
