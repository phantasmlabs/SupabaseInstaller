package httpapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type deliveryEndpoints[T any] struct {
	createSized                                    func(context.Context, string, string, int, int) (T, bool, error)
	createLocal                                    func(context.Context, string, string) (T, bool, error)
	allowSeatA                                     bool
	createSeat                                     func(context.Context, string, string) (T, bool, error)
	list                                           func(context.Context) ([]T, error)
	create                                         func(context.Context, string) (T, bool, error)
	verify                                         func(context.Context, string) (T, error)
	remove                                         func(context.Context, string) error
	label, resource, collection, code              string
	unsupported, failed, changed, cleanup          error
	failureMessage, changedMessage, cleanupMessage string
}

func registerHADeliveries(public, protected *http.ServeMux, guard http.Handler, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	registerHAScale(protected, s, empty)
	registerHASwitch(public, protected, guard, s, empty)
	registerRotations(public, protected, guard, s, empty)
	protected.HandleFunc("GET /api/ha/servers/{id}/app-logs", func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		id := r.PathValue("id")
		if !reservationID.MatchString(id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid server ID")
			return
		}
		rows, err := s.ApplicationLogs(r.Context(), id)
		if err != nil {
			writeHAError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, map[string]any{"seats": rows})
	})
	protected.HandleFunc("POST /api/ha/servers/{id}/app-batches/{seats}", func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		id := r.PathValue("id")
		if !reservationID.MatchString(id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid server ID")
			return
		}
		apps, err := s.StartApps(r.Context(), id, r.PathValue("seats"))
		switch {
		case errors.Is(err, hapreflight.ErrInvalid):
			writeError(w, 400, "INVALID_HA_REQUEST", "Choose AB, AC, BC or ABC")
		case errors.Is(err, hapreflight.ErrAppCleanup):
			writeError(w, 503, "HA_APP_CLEANUP_PENDING", "Check pending shutdown before retrying.")
		case err != nil:
			writeError(w, 409, "HA_APP_BATCH_INCOMPLETE", "Refresh applications and check every requested seat before retrying.")
		default:
			writeJSON(w, 200, map[string]any{"apps": apps})
		}
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HAGateway]{
		list: s.Store.HAGateways, createSeat: s.StartGateway, createLocal: s.StartLocalGateway, verify: s.VerifyGateway, remove: s.StopGateway, allowSeatA: true,
		label: "gateway", resource: "gateways/{seat}", collection: "gateways", code: "HA_GATEWAY_",
		unsupported: nodes.ErrHAGatewayUnsupported, failed: hapreflight.ErrGatewayFailed, changed: hapreflight.ErrGatewayChanged, cleanup: hapreflight.ErrGatewayCleanup,
		failureMessage: "Check the gateway Agent, Envoy image and private network.",
		changedMessage: "Cannot confirm the private gateway and all application routes.",
		cleanupMessage: "Wait for active connections to drain and check the original Agent before retrying gateway shutdown.",
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HAApp]{
		list: s.Store.HAApps, createSeat: s.StartApp, createSized: s.StartSizedApp, verify: s.VerifyApp, remove: s.StopApp, allowSeatA: true,
		label: "application", resource: "apps/{seat}", collection: "apps", code: "HA_APP_",
		unsupported: nodes.ErrHAAppUnsupported, failed: hapreflight.ErrAppFailed, changed: hapreflight.ErrAppChanged, cleanup: hapreflight.ErrAppCleanup,
		failureMessage: "Check the Agent, application images and private network.",
		changedMessage: "Cannot verify application health and writer routes.",
		cleanupMessage: "App shutdown is incomplete. Restore its Agent and retry before stopping any writer proxy.",
	})

	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HAWriter]{
		list: s.Store.HAWriters, createSeat: s.StartWriter, verify: s.VerifyWriter, remove: s.StopWriter, allowSeatA: true,
		label: "writer proxy", resource: "writers/{seat}", collection: "writers", code: "HA_WRITER_",
		unsupported: nodes.ErrHAWriterUnsupported, failed: hapreflight.ErrWriterFailed, changed: hapreflight.ErrWriterChanged, cleanup: hapreflight.ErrWriterCleanup,
		failureMessage: "Check the writer Agent, proxy image and private network.",
		changedMessage: "Cannot verify routing to the current database leader.",
		cleanupMessage: "Writer shutdown is incomplete. Restore its Agent and retry before stopping any replica.",
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HAStandby]{
		list: s.Store.HAStandbys, createSeat: s.StartStandby, verify: s.VerifyStandby, remove: s.StopStandby,
		label: "standby", resource: "standbys/{seat}", collection: "standbys", code: "HA_STANDBY_",
		unsupported: nodes.ErrHAStandbyUnsupported, failed: hapreflight.ErrStandbyFailed, changed: hapreflight.ErrStandbyChanged, cleanup: hapreflight.ErrStandbyCleanup,
		failureMessage: "Check the primary, standby Agent, volumes and private replication network.",
		changedMessage: "Cannot verify standby replication from the current primary.",
		cleanupMessage: "Standby shutdown is incomplete. Restore its Agent and retry before stopping Patroni.",
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HAPrimary]{
		list: s.Store.HAPrimaries, create: s.StartPrimary, verify: s.VerifyPrimary, remove: s.StopPrimary,
		label: "Patroni", resource: "primary", collection: "primaries", code: "HA_PRIMARY_",
		unsupported: nodes.ErrHAPrimaryUnsupported, failed: hapreflight.ErrPrimaryFailed, changed: hapreflight.ErrPrimaryChanged, cleanup: hapreflight.ErrPrimaryCleanup,
		failureMessage: "Check the original seed volumes, Patroni image and etcd quorum before retrying.",
		changedMessage: "Cannot verify the original database and current Patroni leader on seat A.",
		cleanupMessage: "Patroni shutdown is incomplete. Restore the original Agent and retry before stopping etcd.",
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HASeed]{
		list: s.Store.HASeeds, create: s.InitializeSeed, verify: s.VerifySeed,
		label: "database initialization", resource: "seed", collection: "seeds", code: "HA_SEED_",
		unsupported: nodes.ErrHASeedUnsupported, failed: hapreflight.ErrSeedFailed, changed: hapreflight.ErrSeedChanged,
		failureMessage: "Check etcd, the initial database image and seat A. Preserve existing volumes.",
		changedMessage: "The offline database identifier or its storage could not be verified.",
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HADCS]{
		list: s.Store.HADCSs, create: s.StartDCS, verify: s.VerifyDCS, remove: s.StopDCS,
		label: "etcd", resource: "dcs", collection: "dcs", code: "HA_DCS_",
		unsupported: nodes.ErrHADCSUnsupported, failed: hapreflight.ErrDCSFailed, changed: hapreflight.ErrDCSChanged, cleanup: hapreflight.ErrDCSCleanup,
		failureMessage: "Check the isolated network, image and data directories on all three Agents.",
		changedMessage: "Cannot verify the three etcd members. Check Agent connectivity and certificate expiry.",
		cleanupMessage: "Shutdown is incomplete. Restore the original Agents and retry. Data is preserved.",
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HATrust]{
		list: s.Store.HATrusts, create: s.InstallTrust, verify: s.VerifyTrust, remove: s.RemoveTrust,
		label: "certificate", resource: "trust", collection: "trust", code: "HA_TRUST_",
		unsupported: nodes.ErrHATrustUnsupported, failed: hapreflight.ErrTrustFailed, changed: hapreflight.ErrTrustChanged, cleanup: hapreflight.ErrTrustCleanup,
		failureMessage: "Could not install certificates. Check all three Agents before retrying.",
		changedMessage: "Could not verify all current certificates. Check expiry and Agent connections.",
		cleanupMessage: "Certificate cleanup is incomplete. Restore Agent connections and retry removal.",
	})
	registerDelivery(public, protected, guard, empty, deliveryEndpoints[contracts.HAWorkspace]{
		list: s.Store.HAWorkspaces, create: s.PrepareWorkspace, verify: s.VerifyWorkspace, remove: s.RemoveWorkspace,
		label: "workspace", resource: "workspace", collection: "workspaces", code: "HA_WORKSPACE_",
		unsupported: nodes.ErrHAWorkspaceUnsupported, failed: hapreflight.ErrWorkspaceFailed, changed: hapreflight.ErrWorkspaceChanged, cleanup: hapreflight.ErrWorkspaceCleanup,
		failureMessage: "Could not prepare workspaces. Check all three Agents before retrying.",
		changedMessage: "Cannot confirm all three empty workspaces. Check Agent connectivity, ownership and existing data.",
		cleanupMessage: "Workspace cleanup is incomplete. Check Agent connectivity and directory ownership. Preserve all database files.",
	})
}

func registerDelivery[T any](public, protected *http.ServeMux, guard http.Handler, empty func(http.ResponseWriter, *http.Request) bool, d deliveryEndpoints[T]) {
	path := "/api/ha/" + d.collection
	public.Handle(path, guard)
	public.Handle(path+"/", guard)
	protected.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		rows, err := d.list(r.Context())
		if err != nil {
			writeHAError(w, err)
			return
		}
		if rows == nil {
			rows = []T{}
		}
		writeJSON(w, 200, map[string]any{d.collection: rows})
	})
	install := "POST /api/ha/servers/{id}/" + d.resource
	localInstall := install + "/local"
	sizedInstall := install + "/replicas"
	action := func(w http.ResponseWriter, r *http.Request) {
		if r.Pattern != sizedInstall && !empty(w, r) {
			return
		}
		id := r.PathValue("id")
		if !reservationID.MatchString(id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Invalid server or operation ID")
			return
		}
		status := http.StatusOK
		var result T
		var err error
		switch {
		case r.Pattern == install || r.Pattern == localInstall || r.Pattern == sizedInstall:
			var created bool
			if d.createSeat != nil {
				seat := r.PathValue("seat")
				if seat != "B" && seat != "C" && !(d.allowSeatA && seat == "A") {
					writeError(w, 400, "INVALID_HA_REQUEST", "Invalid "+d.label+" seat")
					return
				}
				if r.Pattern == sizedInstall {
					var q struct {
						Rest      int `json:"rest"`
						Functions int `json:"functions"`
					}
					media, _, parseErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
					raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
					if r.URL.RawQuery != "" || parseErr != nil || media != "application/json" || readErr != nil || json.Unmarshal(raw, &q, json.RejectUnknownMembers(true)) != nil || q.Rest < 1 || q.Rest > 100 || q.Functions < 1 || q.Functions > 100 {
						writeError(w, 400, "INVALID_HA_REQUEST", "Supply rest and functions replica counts from 1 to 100")
						return
					}
					result, created, err = d.createSized(r.Context(), id, seat, q.Rest, q.Functions)
				} else {
					start := d.createSeat
					if r.Pattern == localInstall {
						start = d.createLocal
					}
					result, created, err = start(r.Context(), id, seat)
				}
			} else {
				result, created, err = d.create(r.Context(), id)
			}
			if created {
				status = http.StatusCreated
			}
		case r.Method == http.MethodDelete:
			err = d.remove(r.Context(), id)
			status = http.StatusNoContent
		default:
			result, err = d.verify(r.Context(), id)
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, 404, d.code+"NOT_FOUND", "Server or "+d.label+" operation not found. Refresh the list.")
		case errors.Is(err, store.ErrHAConflict):
			writeError(w, 409, d.code+"CONFLICT", "Check the server, allocation and previous "+d.label+" operation before retrying.")
		case d.unsupported != nil && errors.Is(err, d.unsupported):
			writeError(w, 409, d.code+"UNSUPPORTED", "Update all three Agents before continuing.")
		case errors.Is(err, secrets.ErrHAServerSecrets):
			writeError(w, 503, "HA_SERVER_KEYS_UNAVAILABLE", "Could not authenticate project keys. Check the Manager master key.")
		case d.failed != nil && errors.Is(err, d.failed):
			writeError(w, 502, d.code+"FAILED", d.failureMessage)
		case d.changed != nil && errors.Is(err, d.changed):
			writeError(w, 409, d.code+"CHANGED", d.changedMessage)
		case d.cleanup != nil && errors.Is(err, d.cleanup):
			writeError(w, 503, d.code+"CLEANUP_PENDING", d.cleanupMessage)
		case err != nil:
			writeHAError(w, err)
		case status == http.StatusNoContent:
			w.WriteHeader(status)
		default:
			writeJSON(w, status, result)
		}
	}
	protected.HandleFunc(install, action)
	if d.createSized != nil {
		protected.HandleFunc(sizedInstall, action)
	}
	if d.createLocal != nil {
		protected.HandleFunc(localInstall, action)
	}
	if d.remove == nil {
		protected.HandleFunc(install+"/verify", action)
		return
	}
	protected.HandleFunc("POST "+path+"/{id}/verify", action)
	protected.HandleFunc("DELETE "+path+"/{id}", action)
}
