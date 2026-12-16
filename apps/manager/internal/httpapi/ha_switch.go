package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haappgateway"
)

func registerHASwitch(public, protected *http.ServeMux, guard http.Handler, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	public.Handle("/api/ha/switches", guard)
	protected.HandleFunc("GET /api/ha/switches", func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		rows, err := s.Store.HASwitches(r.Context())
		if err != nil {
			writeHAError(w, err)
			return
		}
		if rows == nil {
			rows = []contracts.HASwitch{}
		}
		writeJSON(w, 200, map[string]any{"switches": rows})
	})
	protected.HandleFunc("POST /api/ha/primaries/{id}/gateway-routes", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !empty(w, r) {
			return
		}
		id := r.PathValue("id")
		if !reservationID.MatchString(id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid primary ID")
			return
		}
		result, err := s.GatewayRoutes(r.Context(), id)
		if err != nil {
			writeError(w, 409, "HA_GATEWAY_CHANGED", "Cannot verify the gateway set and application routes.")
			return
		}
		writeJSON(w, 200, result)
	})
	const gateway = "POST /api/ha/primaries/{id}/app-gateway"
	const routes = "POST /api/ha/primaries/{id}/writer-routes"
	const writer = "POST /api/ha/primaries/{id}/writer"
	handle := func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		id, seat := r.PathValue("id"), r.PathValue("seat")
		if !reservationID.MatchString(id) || r.Pattern != gateway && r.Pattern != routes && r.Pattern != writer && seat != "verify" && seat != "A" && seat != "B" && seat != "C" {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid primary ID or destination seat")
			return
		}
		var h any
		var err error
		if r.Pattern == gateway {
			apps, e := s.AppRoutes(r.Context(), id)
			if e != nil {
				writeError(w, 409, "HA_APP_CHANGED", "Cannot verify all managed applications.")
				return
			}
			raw, e := haappgateway.Render(apps)
			if e != nil {
				writeError(w, 409, "HA_APP_CHANGED", "Cannot render the private gateway.")
				return
			}
			ids := make([]string, len(apps))
			for i, a := range apps {
				ids[i] = a.ID
			}
			w.Header().Set("Cache-Control", "no-store")
			h = map[string]any{"primaryId": id, "appIds": ids, "config": json.RawMessage(raw)}
		} else if r.Pattern == routes {
			h, err = s.WriterRoutes(r.Context(), id)
		} else if r.Pattern == writer {
			h, err = s.Writer(r.Context(), id)
		} else if seat == "verify" {
			h, err = s.VerifySwitch(r.Context(), id)
		} else {
			h, err = s.Switch(r.Context(), id, seat)
		}
		switch {
		case err == nil:
			writeJSON(w, 200, h)
		case errors.Is(err, hapreflight.ErrWriterChanged):
			writeError(w, 409, "HA_WRITER_CHANGED", "Cannot confirm every planned writer proxy.")
		case errors.Is(err, store.ErrNotFound):
			writeError(w, 404, "HA_SWITCH_NOT_FOUND", "Primary not found. Refresh the list.")
		case errors.Is(err, store.ErrHAConflict):
			writeError(w, 409, "HA_SWITCH_CONFLICT", "Check both running standbys and the current switch before retrying.")
		case errors.Is(err, nodes.ErrHASwitchUnsupported):
			writeError(w, 409, "HA_SWITCH_UNSUPPORTED", "Update all three Agents before continuing.")
		case errors.Is(err, hapreflight.ErrSwitchPending):
			writeError(w, 503, "HA_SWITCH_PENDING", "Leadership remains unconfirmed. Restore connectivity and retry the same destination.")
		case errors.Is(err, hapreflight.ErrSwitchChanged):
			writeError(w, 409, "HA_SWITCH_CHANGED", "Cannot verify all three Patroni roles.")
		default:
			writeHAError(w, err)
		}
	}
	protected.HandleFunc(gateway, handle)
	protected.HandleFunc(routes, handle)
	protected.HandleFunc(writer, handle)
	protected.HandleFunc("POST /api/ha/primaries/{id}/switch/{seat}", handle)
}
