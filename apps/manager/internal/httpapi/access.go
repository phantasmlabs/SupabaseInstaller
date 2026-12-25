package httpapi

import (
	"net/http"
	"supabase-manager/apps/manager/internal/auth"
)

func registerAccess(public *http.ServeMux, o RouterOptions) {
	public.Handle("/api/access", ProtectAPI(o.Auth, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		u, ok := IdentityFromContext(r.Context())
		if !ok || u.MustChangePassword {
			writeError(w, 403, "ACCESS_DENIED", "Access denied.")
			return
		}
		if r.Method == "GET" && u.Role == "admin" {
			members, e := o.Auth.Service.Members(r.Context(), u)
			if e != nil {
				writeError(w, 503, "UNAVAILABLE", "Account directory unavailable.")
				return
			}
			writeJSON(w, 200, members)
			return
		}
		var in auth.AccessRequest
		if r.Method != "POST" || decodeJSON(w, r, &in) != nil || (in.Action == "create" || in.Action == "role") && (o.ClusterReadOnly || !o.Auth.projectServers) {
			writeError(w, 403, "ACCESS_DENIED", "Access denied.")
			return
		}
		project := o.Auth.k3sSocial["id"]
		if project == "" {
			project = "manager"
		}
		answer, e := o.Auth.Service.Access(r.Context(), u, in, project)
		if e != nil {
			writeError(w, 403, "ACCESS_DENIED", "Check the password, account and a fresh authenticator code.")
			return
		}
		writeJSON(w, 200, map[string]string{"value": answer})
	})))
	// Return only a projected sample. Never expose join plans, credentials or
	// arbitrary project GETs (some contain privileged keys) to read-only staff.
	public.Handle("GET /api/observer", ProtectAPI(o.Auth, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		user, _ := IdentityFromContext(r.Context())
		if !o.Auth.projectServers || user.MustChangePassword || !user.MFA {
			writeError(w, 403, "ACCESS_DENIED", "Verified cluster access required.")
			return
		}
		if r.URL.Query().Get("view") == "audit" {
			if user.Role != "auditor" && user.Role != "admin" || o.ClusterAudit == nil {
				writeError(w, 403, "ACCESS_DENIED", "Audit access required.")
				return
			}
			auditHistory(w, r, o.ClusterAudit, o.Auth.k3sSocial["id"])
			return
		}
		h, err := sampleHealth(r.Context(), o)
		if err != nil {
			writeError(w, 503, "UNAVAILABLE", "Cluster sample unavailable.")
			return
		}
		writeJSON(w, 200, h)
	})))
}
