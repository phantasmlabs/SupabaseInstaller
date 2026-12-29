package httpapi

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/store"
)

func registerHARecoveries(public, protected *http.ServeMux, auth AuthOptions, db hapreflight.ReservationStore) {
	const path = "/api/ha/recoveries"
	guard := ProtectAPI(auth, protected)
	public.Handle(path, guard)
	public.Handle(path+"/", guard)
	invalid := func(w http.ResponseWriter) {
		writeError(w, 400, "INVALID_HA_REQUEST", "Check the recovery identity, revision and request format.")
	}
	reply := func(w http.ResponseWriter, result any, err error) {
		switch {
		case err == nil:
			writeJSON(w, 200, result)
		case errors.Is(err, store.ErrRecoveryProof):
			writeError(w, 403, "INVALID_RECOVERY_PROOF", "Could not verify the recovery report.")
		case errors.Is(err, store.ErrHAConflict):
			writeError(w, 409, "HA_RECOVERY_CONFLICT", "Recovery identity or topology changed. Refresh before retrying.")
		default:
			writeError(w, 503, "HA_RECOVERY_UNAVAILABLE", "Could not access the recovery inventory.")
		}
	}
	body := func(w http.ResponseWriter, r *http.Request) []byte {
		w.Header().Set("Cache-Control", "no-store")
		content, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || content != "application/json" || r.URL.RawQuery != "" {
			return nil
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil || len(raw) == 0 {
			return nil
		}
		return raw
	}
	protected.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.RawQuery != "" || r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
			invalid(w)
			return
		}
		rows, err := db.ListHARecoveries(r.Context())
		reply(w, map[string]any{"recoveries": rows}, err)
	})
	protected.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var req store.HARecoveryRegistration
		if json.Unmarshal(body(w, r), &req, json.RejectUnknownMembers(true)) != nil || !req.Valid() {
			invalid(w)
			return
		}
		item, err := db.EnrollHARecovery(r.Context(), req)
		reply(w, item, err)
	})
	protected.HandleFunc("DELETE "+path+"/{project}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		revision, err := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
		if err != nil || revision < 1 || r.URL.RawQuery != "revision="+strconv.FormatInt(revision, 10) ||
			r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
			invalid(w)
			return
		}
		item, err := db.RetireHARecovery(r.Context(), r.PathValue("project"), revision)
		reply(w, item, err)
	})
	// Controller reports use their own pinned Ed25519 key, never browser credentials.
	public.HandleFunc("POST "+path+"/{project}/report", func(w http.ResponseWriter, r *http.Request) {
		raw := body(w, r)
		headers := r.Header.Values("X-HA-Signature")
		if raw == nil || len(headers) != 1 || len(headers[0]) != ed25519.SignatureSize*2 {
			invalid(w)
			return
		}
		signature, err := hex.DecodeString(headers[0])
		if err != nil {
			invalid(w)
			return
		}
		item, err := db.ReportHARecovery(r.Context(), r.PathValue("project"), raw, signature)
		reply(w, item, err)
	})
}
