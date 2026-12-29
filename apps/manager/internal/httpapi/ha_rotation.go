package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"supabase-manager/internal/nodeidentity"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func registerRotations(public, protected *http.ServeMux, guard http.Handler, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	const path = "/api/ha/trust-rotations"
	const prepare = "POST " + path + "/{id}"
	const verify = prepare + "/verify"
	const preview = prepare + "/{next}/postgres/{goal}/preview"
	const apply = prepare + "/{next}/postgres/{goal}/apply/{digest}"
	const jointPreview = prepare + "/{next}/joint/{goal}/preview"
	const jointApply = prepare + "/{next}/joint/{goal}/apply/{digest}"
	const complete = prepare + "/{next}/joint/complete"
	const remove = "DELETE " + path + "/{id}/{next}"
	public.Handle(path, guard)
	public.Handle(path+"/", guard)
	handle := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !empty(w, r) {
			return
		}
		id, next := r.PathValue("id"), r.PathValue("next")
		if r.Method != "GET" && !reservationID.MatchString(id) || r.Method == "DELETE" && (!reservationID.MatchString(next) || next == id) {
			writeError(w, 400, "INVALID_HA_REQUEST", "Check certificate IDs.")
			return
		}
		var err error
		var row contracts.HATrustRotation
		status := 200
		switch r.Pattern {
		case complete:
			if !reservationID.MatchString(next) || next == id {
				writeError(w, 400, "INVALID_HA_REQUEST", "Check certificate IDs.")
				return
			}
			err = s.CompleteJointTrust(r.Context(), id, next)
			if err == nil {
				w.WriteHeader(204)
				return
			}
			if errors.Is(err, hapreflight.ErrTrustCleanup) {
				writeError(w, 503, "HA_TRUST_HANDOFF_PENDING", "Old certificate removal is pending. Retry the same generation pair.")
				return
			}
		case preview, apply, jointPreview, jointApply:
			goalText, digest := r.PathValue("goal"), r.PathValue("digest")
			goal, e := strconv.Atoi(goalText)
			if !reservationID.MatchString(next) || next == id || e != nil || len(goalText) != 1 || goal < 0 || goal > 9 || goal%3 != 0 || (r.Pattern == apply || r.Pattern == jointApply) && !nodeidentity.ValidFingerprint(digest) {
				writeError(w, 400, "INVALID_HA_REQUEST", "Check the generation IDs, phase and plan digest.")
				return
			}
			var plan hapreflight.PostgresReloadPlan
			if r.Pattern == jointPreview || r.Pattern == jointApply {
				plan, err = s.PlanJointReload(r.Context(), id, next, goal)
			} else {
				plan, err = s.PlanPostgresReload(r.Context(), id, next, goal)
			}
			if err != nil {
				break
			}
			body, e := json.Marshal(plan)
			if e != nil {
				err = e
				break
			}
			hash := fmt.Sprintf("%x", sha256.Sum256(body))
			if r.Pattern == preview || r.Pattern == jointPreview {
				writeJSON(w, 200, map[string]any{"joint": plan.Checkpoint.Joint, "currentId": id, "nextId": next, "goal": goal, "verified": plan.Checkpoint.Verified, "pending": plan.Checkpoint.Pending, "revision": plan.Checkpoint.Revision, "seatSha256": plan.SHA256, "digest": hash})
				return
			}
			if digest != hash {
				err = store.ErrHAConflict
				break
			}
			err = s.ApplyPostgresReload(r.Context(), plan)
			if err == nil {
				w.WriteHeader(204)
				return
			}
		case prepare:
			var created bool
			row, created, err = s.PrepareTrustRotation(r.Context(), id)
			if created {
				status = 201
			}
		case verify:
			row, err = s.VerifyTrustRotation(r.Context(), id)
		case remove:
			err = s.RemoveTrustRotation(r.Context(), id, next)
			if err == nil {
				w.WriteHeader(204)
				return
			}
		default:
			var rows []contracts.HATrustRotation
			rows, err = s.TrustRotations(r.Context())
			if err == nil {
				if rows == nil {
					rows = []contracts.HATrustRotation{}
				}
				writeJSON(w, 200, map[string]any{"rotations": rows})
				return
			}
		}
		switch {
		case err == nil:
			writeJSON(w, status, row)
		case errors.Is(err, store.ErrNotFound):
			writeError(w, 404, "HA_ROTATION_NOT_FOUND", "Refresh the certificate records.")
		case errors.Is(err, nodes.ErrHAPostgresReloadUnsupported):
			writeError(w, 409, "HA_RELOAD_UNSUPPORTED", "Check the PostgreSQL reload configuration on each Agent.")
		case errors.Is(err, nodes.ErrHATrustRotationUnsupported):
			writeError(w, 409, "HA_ROTATION_UNSUPPORTED", "Upgrade all Agents before preparing rotation.")
		case errors.Is(err, hapreflight.ErrTrustCleanup):
			writeError(w, 503, "HA_ROTATION_CLEANUP", "Restore Agent connectivity and retry candidate removal.")
		case errors.Is(err, hapreflight.ErrTrustFailed):
			writeError(w, 502, "HA_ROTATION_FAILED", "Candidate delivery was not confirmed. Check all Agents.")
		case errors.Is(err, store.ErrHAConflict), errors.Is(err, hapreflight.ErrTrustChanged):
			writeError(w, 409, "HA_ROTATION_CONFLICT", "Recheck both certificate generations and all seats.")
		default:
			writeError(w, 503, "HA_ROTATION_UNAVAILABLE", "Could not confirm the rotation state.")
		}
	}
	for _, pattern := range []string{"GET " + path, prepare, verify, remove, preview, apply, jointPreview, jointApply, complete} {
		protected.HandleFunc(pattern, handle)
	}
}
