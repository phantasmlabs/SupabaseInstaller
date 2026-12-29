package httpapi

import (
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func registerHAServers(public, protected *http.ServeMux, guard http.Handler, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	const path = "/api/ha/servers"
	public.Handle(path, guard)
	public.Handle(path+"/", guard)
	registerHAFunctions(protected, s, empty)
	registerHABackupPolicy(protected, s, empty)
	protected.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		servers, err := s.Store.HAServers(r.Context())
		if err != nil {
			writeHAError(w, err)
			return
		}
		if servers == nil {
			servers = []contracts.HAServer{}
		}
		status, err := s.Store.HAMaintenanceStatus(r.Context())
		if err != nil {
			writeHAError(w, err)
			return
		}
		response := map[string]any{"servers": servers, "maintenance": status.Holds, "shutdowns": status.Shutdowns, "runtimeCleanups": status.RuntimeCleanups, "maintenanceRuns": status.Runs, "dataPurges": status.DataPurges}
		writeJSON(w, 200, response)
	})
	protected.HandleFunc("DELETE "+path+"/{id}/maintenance/{key}/data/{run}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		j := store.HAShutdown{Server: r.PathValue("id"), Hold: r.PathValue("key"), Run: r.PathValue("run")}
		var req struct {
			Confirm string `json:"confirm"`
		}
		content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 256))
		if !reservationID.MatchString(j.Server) || !reservationID.MatchString(j.Hold) || !reservationID.MatchString(j.Run) || readErr != nil || content != "application/json" || r.URL.RawQuery != "" || json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)) != nil || req.Confirm != "DELETE "+j.Server {
			writeError(w, 400, "INVALID_HA_REQUEST", "Confirm permanent data deletion with DELETE followed by the exact server ID.")
			return
		}
		err := s.PurgeData(r.Context(), j)
		switch {
		case errors.Is(err, store.ErrHAConflict):
			writeError(w, 409, "HA_DATA_PURGE_CONFLICT", "Check maintenance, runtime cleanup, and all three node probes.")
		case errors.Is(err, hapreflight.ErrPurgePending):
			writeError(w, 503, "HA_DATA_PURGE_PENDING", "Data deletion is pending. Manager will resume it.")
		case err != nil:
			writeHAError(w, err)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	maintenance := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !empty(w, r) {
			return
		}
		id, key := r.PathValue("id"), r.PathValue("key")
		if !reservationID.MatchString(id) || !reservationID.MatchString(key) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid server or maintenance operation.")
			return
		}
		var err error
		if run := r.PathValue("run"); run != "" {
			if !reservationID.MatchString(run) {
				writeError(w, 400, "INVALID_HA_REQUEST", "Invalid shutdown run.")
				return
			}
			job := store.HAShutdown{Server: id, Hold: key, Run: run}
			if r.Method == http.MethodDelete || r.PathValue("current") != "" {
				if current, next := r.PathValue("current"), r.PathValue("next"); current != "" {
					if !reservationID.MatchString(current) || !reservationID.MatchString(next) || current == next {
						writeError(w, 400, "INVALID_HA_REQUEST", "Invalid certificate generations.")
						return
					}
					if r.Method == http.MethodPost {
						err = s.SwitchStoppedTrust(r.Context(), job, current, next)
						if errors.Is(err, hapreflight.ErrShutdownPending) {
							writeError(w, 503, "HA_TRUST_HANDOFF_PENDING", "Old certificate removal is pending. Keep maintenance active and retry the same handoff.")
							return
						}
					} else {
						err = s.RevokeTrustPair(r.Context(), job, current, next)
					}
				} else {
					err = s.CleanupRuntime(r.Context(), job)
				}
				if errors.Is(err, hapreflight.ErrShutdownPending) {
					writeError(w, 503, "HA_RUNTIME_CLEANUP_PENDING", "Manager will resume shutdown and remove the run certificates. Database volumes are retained.")
					return
				}
			} else {
				err = s.Shutdown(r.Context(), job)
			}
			if errors.Is(err, hapreflight.ErrShutdownPending) {
				writeError(w, 503, "HA_SHUTDOWN_PENDING", "Shutdown was requested. The Manager will retry until all stops are confirmed.")
				return
			}
		} else if r.Method == http.MethodPost {
			err = s.Store.HoldHA(r.Context(), id, key)
		} else {
			err = s.Store.ReleaseHAHold(r.Context(), id, key)
		}
		if errors.Is(err, store.ErrHAConflict) {
			writeError(w, 409, "HA_MAINTENANCE_CONFLICT", "Refresh the server and check the run, maintenance hold, pending shutdown, switch, or certificate rotation.")
			return
		}
		if err != nil {
			writeHAError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	protected.HandleFunc("POST "+path+"/{id}/maintenance/{key}/shutdown/{run}", maintenance)
	protected.HandleFunc("DELETE "+path+"/{id}/maintenance/{key}/runtime/{run}", maintenance)
	protected.HandleFunc("DELETE "+path+"/{id}/maintenance/{key}/runtime/{run}/trust/{current}/{next}", maintenance)
	protected.HandleFunc("POST "+path+"/{id}/maintenance/{key}/runtime/{run}/trust/{current}/{next}", maintenance)
	protected.HandleFunc("POST "+path+"/{id}/maintenance/{key}", maintenance)
	protected.HandleFunc("DELETE "+path+"/{id}/maintenance/{key}", maintenance)
	const prepare = "POST /api/ha/allocations/{id}/server"
	action := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		if !reservationID.MatchString(id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid allocation or server ID")
			return
		}
		var result contracts.HAServer
		var err error
		status := http.StatusOK
		if r.Pattern == prepare {
			var request struct {
				Slug string `json:"slug"`
			}
			content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
			if readErr != nil || content != "application/json" || r.URL.RawQuery != "" ||
				json.Unmarshal(raw, &request, json.RejectUnknownMembers(true)) != nil || !contracts.ValidServerSlug(request.Slug) {
				writeError(w, 400, "INVALID_HA_REQUEST", "Send only a slug of 1–63 lowercase letters, digits or internal hyphens.")
				return
			}
			var created bool
			result, created, err = s.PrepareServer(r.Context(), id, request.Slug)
			if created {
				status = http.StatusCreated
			}
		} else if !empty(w, r) {
			return
		} else if r.Method == http.MethodDelete {
			err = s.Store.RetireHAServer(r.Context(), id)
			status = http.StatusNoContent
		} else {
			result, err = s.VerifyServer(r.Context(), id)
		}
		switch {
		case errors.Is(err, secrets.ErrHAServerSecrets):
			writeError(w, 503, "HA_SERVER_KEYS_UNAVAILABLE", "Could not authenticate the project keys. Check the Manager master key and database before retrying.")
		case errors.Is(err, store.ErrNotFound):
			writeError(w, 404, "HA_SERVER_NOT_FOUND", "Allocation or prepared server not found. Refresh allocations.")
		case errors.Is(err, store.ErrHAConflict):
			writeError(w, 409, "HA_SERVER_CONFLICT", "Check the slug, HTTP host, allocation and server state. A retired identity cannot be prepared again.")
		case err != nil:
			writeHAError(w, err)
		case status == http.StatusNoContent:
			w.WriteHeader(status)
		default:
			writeJSON(w, status, result)
		}
	}
	protected.HandleFunc(prepare, action)
	protected.HandleFunc("POST "+path+"/{id}/verify", action)
	protected.HandleFunc("DELETE "+path+"/{id}", action)
}
