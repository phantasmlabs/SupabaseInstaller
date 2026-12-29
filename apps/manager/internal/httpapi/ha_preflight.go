package httpapi

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func registerHAPreflight(public, protected *http.ServeMux, options RouterOptions) {
	const path = "/api/ha/preflight"
	s := hapreflight.New(options.Nodes, options.Projects.Projects, options.Backups)
	if options.HAReservations != nil {
		registerHARecoveries(public, protected, options.Auth, options.HAReservations)
		if options.Projects.AuthAdmin != nil && options.Projects.AuthAdmin.SocialHA != nil {
			handlers := projectHandlers{options.Projects}
			reports := hapreflight.Reservations{Checks: s, Store: options.HAReservations, Agent: options.Nodes, Cipher: options.HACipher}
			protected.HandleFunc("GET /api/ha/servers/{id}/auth/login-report", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				id := r.PathValue("id")
				admin := options.Projects.AuthAdmin
				if reservationID.MatchString(id) && admin.HAReportReady(r.Context(), id) {
					report, err := reports.LoginReport(r.Context(), id)
					if err == nil && admin.HAReportReady(r.Context(), id) {
						writeJSON(w, 200, report)
						return
					}
				}
				writeError(w, 503, "LOGIN_REPORT_UNAVAILABLE", "HA login report unavailable")
			})
			protected.HandleFunc("GET /api/ha/servers/{id}/auth/social/{provider}", handlers.haSocial)
			protected.HandleFunc("PUT /api/ha/servers/{id}/auth/social/{provider}", handlers.haSocial)
		}
		registerHAReservations(public, protected, options.Auth, hapreflight.Reservations{Checks: s, Store: options.HAReservations, Agent: options.Nodes, Cipher: options.HACipher})
	}
	public.Handle(path, ProtectAPI(options.Auth, protected))
	protected.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		inventory, err := s.Inventory(r.Context())
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "HA_INVENTORY_UNAVAILABLE", "Could not read the cluster inventory")
			return
		}
		writeJSON(w, http.StatusOK, inventory)
	})
	protected.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		plan, ok := readHAPlan(w, r)
		if !ok {
			return
		}
		report, err := s.Check(r.Context(), plan)
		if err != nil {
			writeHAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, report)
	})
}

func readHAPlan(w http.ResponseWriter, r *http.Request) (contracts.HAPreflightPlan, bool) {
	content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil || r.URL.RawQuery != "" || content != "application/json" {
		writeError(w, http.StatusBadRequest, "INVALID_HA_REQUEST", "Send one JSON plan without query parameters")
		return contracts.HAPreflightPlan{}, false
	}
	plan, err := contracts.DecodeHAPreflightPlan(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_HA_REQUEST", "Send the complete HA preflight plan without extra or repeated fields")
		return contracts.HAPreflightPlan{}, false
	}
	return plan, true
}

func writeHAError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, hapreflight.ErrAllocationChanged):
		writeError(w, 409, "HA_ALLOCATION_CHANGED", "The allocated nodes, ports or available capacity have changed. Review the Agents before proceeding.")
	case errors.Is(err, hapreflight.ErrStageChanged):
		writeError(w, 409, "HA_STAGE_CHANGED", "Could not recheck all three files. Check the reservation, Agent connections and file digests.")
	case errors.Is(err, nodes.ErrHAStageUnsupported):
		writeError(w, 409, "HA_STAGE_UNSUPPORTED", "Update all three Agents to support configuration staging.")
	case errors.Is(err, hapreflight.ErrStageFailed):
		writeError(w, 502, "HA_STAGE_FAILED", "Staging failed. No configuration remains from this attempt. Check all three Agents and retry.")
	case errors.Is(err, hapreflight.ErrCleanupPending):
		writeError(w, 503, "HA_STAGE_CLEANUP_PENDING", "Cleanup is incomplete. Check the Agent connections and retry cleanup in reservations.")
	case errors.Is(err, hapreflight.ErrInvalid):
		writeError(w, http.StatusUnprocessableEntity, "INVALID_HA_PLAN", "Check the HA mode, selected node generations, routes, service pools and numeric limits")
	case errors.Is(err, hapreflight.ErrBusy):
		writeError(w, http.StatusTooManyRequests, "HA_PREFLIGHT_BUSY", "Other cluster checks are running. Retry shortly.")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "HA_RESERVATION_NOT_FOUND", "This reservation has expired or was released. Refresh the list.")
	case errors.Is(err, store.ErrHAConflict):
		writeError(w, 409, "HA_RESERVATION_CONFLICT", "The plan is no longer available. Check the current nodes, port reservations, capacity and recovery point.")
	default:
		writeError(w, http.StatusServiceUnavailable, "HA_PREFLIGHT_UNAVAILABLE", "Could not verify the current inventory. Refresh and retry.")
	}
}

var reservationID = regexp.MustCompile("^[a-f0-9]{32}$")

func registerHAReservations(public, protected *http.ServeMux, auth AuthOptions, s hapreflight.Reservations) {
	const path = "/api/ha/reservations"
	guard := ProtectAPI(auth, protected)
	public.Handle(path, guard)
	public.Handle(path+"/", guard)
	protected.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		p, ok := readHAPlan(w, r)
		if !ok {
			return
		}
		claim, err := s.Reserve(r.Context(), p)
		if err != nil {
			writeHAError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, claim)
	})
	empty := func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Cache-Control", "no-store")
		if r.ContentLength != 0 || r.URL.RawQuery != "" || len(r.TransferEncoding) > 0 {
			writeError(w, 400, "INVALID_HA_REQUEST", "Send no body or query parameters")
			return false
		}
		return true
	}
	registerHAAllocations(public, protected, guard, s, empty)
	registerHAServers(public, protected, guard, s, empty)
	registerFunctionToken(protected, auth, s)
	registerHADeliveries(public, protected, guard, s, empty)
	protected.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		rows, err := s.Store.ListHAReservations(r.Context())
		if err != nil {
			writeHAError(w, err)
			return
		}
		if rows == nil {
			rows = []contracts.HAReservation{}
		}
		writeJSON(w, 200, map[string]any{"reservations": rows})
	})
	const stages = "/api/ha/stages"
	public.Handle(stages, guard)
	public.Handle(stages+"/", guard)
	protected.HandleFunc("GET "+stages, func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		rows, err := s.Store.HAStages(r.Context())
		if err != nil {
			writeHAError(w, err)
			return
		}
		if rows == nil {
			rows = []contracts.HAStage{}
		}
		writeJSON(w, 200, map[string]any{"stages": rows})
	})
	action := func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		id := r.PathValue("id")
		if !reservationID.MatchString(id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid reservation or stage ID")
			return
		}
		switch r.Pattern {
		case "POST " + stages + "/{id}/verify":
			out, err := s.VerifyStage(r.Context(), id)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, 404, "HA_STAGE_NOT_FOUND", "Stage or reservation not found. Refresh the list.")
				} else {
					writeHAError(w, err)
				}
				return
			}
			writeJSON(w, 200, out)
			return
		case "POST " + path + "/{id}/stage":
			out, err := s.Stage(r.Context(), id)
			if err != nil {
				writeHAError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, out)
			return
		case "DELETE " + stages + "/{id}":
			if err := s.Discard(r.Context(), id); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, 404, "HA_STAGE_NOT_FOUND", "Stage not found. Refresh the list.")
				} else {
					writeHAError(w, err)
				}
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case "DELETE " + path + "/{id}":
			if err := s.Store.ReleaseHAReservation(r.Context(), id); err != nil {
				writeHAError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		out, err := s.Verify(r.Context(), id)
		if err != nil {
			writeHAError(w, err)
			return
		}
		writeJSON(w, 200, out)
	}
	protected.HandleFunc("DELETE "+path+"/{id}", action)
	protected.HandleFunc("POST "+path+"/{id}/verify", action)
	protected.HandleFunc("POST "+path+"/{id}/stage", action)
	protected.HandleFunc("POST "+stages+"/{id}/verify", action)
	protected.HandleFunc("DELETE "+stages+"/{id}", action)
}
