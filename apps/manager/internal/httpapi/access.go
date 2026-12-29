package httpapi

import (
	"net/http"
	"supabase-manager/apps/manager/internal/auth"
)

func accessProjects(r *http.Request, o RouterOptions, u auth.Identity) ([]auth.ProjectGrant, error) {
	b := o.Auth.k3sSocial
	if b != nil && (!o.Auth.projectServers || o.Projects.AuthAdmin != nil && !o.Projects.AuthAdmin.BoundProject(r.Context(), b["id"])) {
		return nil, auth.ErrUnauthenticated
	}
	return o.Auth.Service.ProjectDirectory(r.Context(), u, b["id"], b["name"])
}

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
		if r.Method != "POST" || decodeJSON(w, r, &in) != nil || (in.Action == "create" || in.Action == "role" || in.Action == "grant") && (o.ClusterReadOnly || u.Role != "admin" || !u.MFA) {
			writeError(w, 403, "ACCESS_DENIED", "Access denied.")
			return
		}
		project := o.Auth.k3sSocial["id"]
		if in.Action == "create" || in.Action == "grant" {
			// Older single-cluster clients had no project selector.
			if in.Project == "" && in.Action == "create" {
				in.Project = project
			}
			choices, err := accessProjects(r, o, u)
			if err == nil {
				for _, p := range choices {
					if p.ID == in.Project {
						in.ProjectKind = p.Kind
						break
					}
				}
			}
			if in.ProjectKind == "" {
				writeError(w, 403, "ACCESS_DENIED", "Select an existing project.")
				return
			}
		}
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
		projects, err := accessProjects(r, o, user)
		if err != nil || o.ClusterAudit == nil {
			writeError(w, 403, "ACCESS_DENIED", "Verified project access required.")
			return
		}
		query := r.URL.Query()
		if query.Get("view") == "projects" {
			writeJSON(w, 200, projects)
			return
		}
		id := query.Get("project")
		if id == "" && !query.Has("project") {
			id = o.Auth.k3sSocial["id"]
		}
		var selected auth.ProjectGrant
		for _, p := range projects {
			if p.ID == id {
				selected = p
				break
			}
		}
		if selected.ID == "" || len(query["project"]) > 1 || len(query["view"]) > 1 {
			writeError(w, 403, "ACCESS_DENIED", "Project access required.")
			return
		}
		if query.Get("view") == "audit" {
			if selected.Role != "auditor" && selected.Role != "admin" {
				writeError(w, 403, "ACCESS_DENIED", "Audit access required.")
				return
			}
			if selected.Kind == "compose" {
				composeAudit(w, r, o, id)
				return
			}
			auditHistory(w, r, o.ClusterAudit, id)
			return
		}
		if selected.Kind == "compose" {
			var status, health, updated string
			if o.ClusterAudit.DB().QueryRowContext(r.Context(), "SELECT status,health,updated_at FROM projects WHERE id=?", id).Scan(&status, &health, &updated) != nil {
				writeError(w, 503, "UNAVAILABLE", "Project sample unavailable.")
				return
			}
			writeJSON(w, 200, map[string]string{"status": status, "health": health, "updatedAt": updated})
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

// Exclude raw operation payloads, errors and step logs from read-only exports.
func composeAudit(w http.ResponseWriter, r *http.Request, o RouterOptions, id string) {
	fail := func() { writeError(w, 503, "UNAVAILABLE", "Audit history unavailable.") }
	rows, e := o.ClusterAudit.DB().QueryContext(r.Context(), `
 SELECT id,type,status,coalesce(unixepoch(created_at),0) t FROM operations WHERE project_id=?
 UNION ALL SELECT id,action,outcome,started FROM cluster_audit WHERE project=?
 ORDER BY t DESC,id DESC LIMIT 500`, id, id)
	if e != nil {
		fail()
		return
	}
	defer rows.Close()
	events := []auditEvent{}
	for rows.Next() {
		var item auditEvent
		if rows.Scan(&item.ID, &item.Action, &item.Outcome, &item.At) != nil {
			fail()
			return
		}
		events = append(events, item)
	}
	if rows.Err() != nil {
		fail()
		return
	}
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="project-audit.json"`)
	}
	writeJSON(w, 200, events)
}
