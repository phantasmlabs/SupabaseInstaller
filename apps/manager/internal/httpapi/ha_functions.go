package httpapi

import (
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"time"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haedge"
	"supabase-manager/internal/nodeidentity"
)

func registerHAFunctions(mux *http.ServeMux, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	const path = "/api/ha/servers/{id}/functions"
	const resumePath = "POST " + path + "/resume/{gateway}/{name}/{target}"
	const drainPath = "POST " + path + "/drain/{gateway}/{name}/{target}"
	const rollbackPath = "POST " + path + "/rollback-batch"
	const batchPath = "POST " + path + "/rollout-batch"
	const rollPath = "POST " + path + "/rollout"
	const selectPath = "POST " + path + "/select"
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		invalid := func() {
			writeError(w, 400, "HA_FUNCTION_INVALID", "Check the function name, source and release identifiers.")
		}
		if !reservationID.MatchString(id) || r.URL.RawQuery != "" {
			invalid()
			return
		}
		var err error
		if r.Pattern == drainPath || r.Pattern == resumePath {
			if !empty(w, r) {
				return
			}
			gateway, name, target := r.PathValue("gateway"), r.PathValue("name"), r.PathValue("target")
			if !reservationID.MatchString(gateway) || !contracts.ValidHAFunctionName(name) || !nodeidentity.ValidFingerprint(target) {
				invalid()
				return
			}
			if r.Pattern == resumePath {
				err = s.ResumeRolloutSeat(r.Context(), id, gateway, name, target)
			} else {
				err = s.DrainRolloutGate(r.Context(), id, gateway, name, target)
			}
		} else if r.Method == "DELETE" {
			if !empty(w, r) {
				return
			}
			name, digest := r.PathValue("name"), r.PathValue("sha256")
			if !contracts.ValidHAFunctionName(name) || !nodeidentity.ValidFingerprint(digest) {
				invalid()
				return
			}
			err = s.Store.DeleteHAFunction(r.Context(), id, name, digest)
		} else if r.Method == "GET" {
			if !empty(w, r) {
				return
			}
			var rows []contracts.HAFunctionVersion
			rows, err = s.Store.HAFunctionVersions(r.Context(), id)
			if err == nil {
				if rows == nil {
					rows = []contracts.HAFunctionVersion{}
				}
				writeJSON(w, 200, map[string]any{"versions": rows})
				return
			}
		} else {
			media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 6*contracts.MaxHAFunctionSourceBytes+1024))
			defer clear(raw)
			if media != "application/json" || e != nil {
				invalid()
				return
			}
			if r.Pattern == rollbackPath {
				var rollback struct {
					Expected string                   `json:"expected"`
					Batch    hapreflight.RolloutBatch `json:"batch"`
				}
				if len(raw) > 1024 || json.Unmarshal(raw, &rollback, json.RejectUnknownMembers(true)) != nil {
					invalid()
					return
				}
				err = s.RollbackFunctionBatch(r.Context(), id, rollback.Expected, rollback.Batch)
			} else if r.Pattern == batchPath {
				var batch hapreflight.RolloutBatch
				if len(raw) > 1024 || json.Unmarshal(raw, &batch, json.RejectUnknownMembers(true)) != nil {
					invalid()
					return
				}
				err = s.RunRolloutBatch(r.Context(), id, batch)
			} else if r.Pattern == selectPath || r.Pattern == rollPath {
				var v struct {
					Name     string  `json:"name"`
					SHA256   *string `json:"sha256"`
					Expected *string `json:"expected"`
				}
				if json.Unmarshal(raw, &v, json.RejectUnknownMembers(true)) != nil || v.SHA256 == nil || v.Expected == nil {
					invalid()
					return
				}
				if r.Pattern == rollPath {
					err = s.RollFunction(r.Context(), id, v.Name, *v.SHA256, *v.Expected)
				} else {
					err = s.SelectFunction(r.Context(), id, v.Name, *v.SHA256, *v.Expected)
				}
			} else {
				var v struct {
					Name   string            `json:"name"`
					Source *string           `json:"source,omitempty"`
					Files  map[string]string `json:"files,omitempty"`
				}
				if json.Unmarshal(raw, &v, json.RejectUnknownMembers(true)) != nil {
					invalid()
					return
				}
				var source []byte
				if v.Source != nil && v.Files == nil && contracts.ValidHAFunctionSource([]byte(*v.Source)) {
					source = []byte(*v.Source)
				} else if v.Source == nil && v.Files != nil {
					source, err = contracts.PackHAFunction(v.Files)
					if err != nil {
						invalid()
						return
					}
				} else {
					invalid()
					return
				}
				defer clear(source)
				var receipt contracts.HAFunctionVersion
				receipt, err = s.StageFunction(r.Context(), id, v.Name, source)
				if err == nil {
					w.Header().Set("X-Operation-ID", receipt.OperationID)
					if r.Header.Get("Prefer") == "return=representation" {
						w.Header().Set("Preference-Applied", "return=representation")
						writeJSON(w, 200, receipt)
						return
					}
				}
			}
		}
		switch {
		case err == nil:
			w.WriteHeader(204)
		case errors.Is(err, hapreflight.ErrRolloutCapacity):
			writeError(w, 409, "HA_ROLLOUT_CAPACITY", "Remaining replicas fall below the deployment minimum.")
		case errors.Is(err, hapreflight.ErrRolloutEdge):
			writeError(w, 503, "HA_ROLLOUT_EDGE", "Check private upstream connectivity and seat isolation.")
		case errors.Is(err, hapreflight.ErrFunctionInvalid):
			invalid()
		case errors.Is(err, store.ErrHAConflict), errors.Is(err, store.ErrNotFound):
			writeError(w, 409, "HA_FUNCTION_CONFLICT", "Refresh versions and check the server, application state and release limits.")
		default:
			writeError(w, 500, "HA_FUNCTION_FAILED", "Unable to process the private function.")
		}
	}
	mux.HandleFunc("GET "+path, handler)
	mux.HandleFunc("POST "+path, handler)
	mux.HandleFunc(selectPath, handler)
	mux.HandleFunc(rollPath, handler)
	mux.HandleFunc(batchPath, handler)
	mux.HandleFunc(rollbackPath, handler)
	mux.HandleFunc(drainPath, handler)
	mux.HandleFunc(resumePath, handler)
	mux.HandleFunc("GET "+path+"/seats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !empty(w, r) {
			return
		}
		id := r.PathValue("id")
		if !reservationID.MatchString(id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid server ID")
			return
		}
		rows, err := s.ReleaseSeats(r.Context(), id)
		if err != nil {
			writeHAError(w, err)
			return
		}
		progress, err := s.Store.HARolloutSeats(r.Context(), id)
		if err != nil {
			writeHAError(w, err)
			return
		}
		second := os.Getenv("HA_EDGE_SECOND_DIR")
		managed := haedge.Configured(os.Getenv("HA_EDGE_DIR"), second, id)
		count := 0
		if managed {
			count = 1
			if second != "" {
				count = 2
			}
		}
		writeJSON(w, 200, map[string]any{"seats": rows, "rollout": progress, "managedEdge": managed, "edgeCount": count})
	})
	mux.HandleFunc("DELETE "+path+"/{name}/{sha256}", handler)
}

func registerFunctionToken(mux *http.ServeMux, auth AuthOptions, s hapreflight.Reservations) {
	mux.HandleFunc("POST /api/ha/servers/{id}/functions/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		var input struct {
			Password string `json:"password"`
		}
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		defer clear(raw)
		if err != nil || media != "application/json" || r.URL.RawQuery != "" || !reservationID.MatchString(id) || json.Unmarshal(raw, &input, json.RejectUnknownMembers(true)) != nil || input.Password == "" {
			writeError(w, 400, "HA_FUNCTION_INVALID", "Administrator password required.")
			return
		}
		who, ok := IdentityFromContext(r.Context())
		if !ok || auth.Service == nil || auth.Service.VerifyPassword(r.Context(), who, input.Password) != nil {
			writeError(w, 401, "RECENT_AUTH_REQUIRED", "Confirm administrator password.")
			return
		}
		server, err := s.Store.HAServer(r.Context(), id)
		if err != nil || server.State != "prepared" {
			writeError(w, 409, "HA_FUNCTION_CONFLICT", "Check server state.")
			return
		}
		envelope, err := s.Store.HAServerEnvelope(r.Context(), server)
		if err == nil {
			keys, e := s.Cipher.OpenHAServerEnvelope(server, envelope)
			if e == nil {
				token, expires, e := secrets.PrivateProbeToken(keys, time.Now())
				if e == nil {
					writeJSON(w, 200, map[string]any{"token": token, "expiresAt": expires})
					return
				}
			}
		}
		writeError(w, 503, "HA_FUNCTION_FAILED", "Private token unavailable.")
	})
}
