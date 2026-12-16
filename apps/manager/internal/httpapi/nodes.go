package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

// Only the one-time, proof-of-possession exchange bypasses session cookies.
// All inventory and live reads use the normal administrator middleware.
func registerNodes(public, protected *http.ServeMux, options RouterOptions) {
	service := options.Nodes
	public.HandleFunc("POST "+nodeidentity.EnrollmentPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		controller := http.NewResponseController(w)
		if controller.SetReadDeadline(time.Now().Add(5*time.Second)) == nil {
			defer controller.SetReadDeadline(time.Time{})
		}
		var input nodeidentity.Enrollment
		if !nodeInput(w, r, &input) {
			return
		}
		grant, err := service.Enroll(r.Context(), input)
		if err != nil {
			writeError(w, http.StatusForbidden, "ENROLLMENT_DENIED", "Node registration failed")
			return
		}
		writeJSON(w, http.StatusOK, grant)
	})
	if options.Projects.Projects != nil && options.Projects.Installer != nil {
		handlers := projectHandlers{options: options.Projects}
		protected.HandleFunc("POST /api/nodes/{node}/projects", handlers.create)
		protected.HandleFunc("GET /api/nodes/{node}/projects", func(w http.ResponseWriter, r *http.Request) {
			all, err := options.Projects.Projects.List(r.Context())
			projects := make([]map[string]string, 0)
			for _, p := range all {
				if p.Deployment.NodeID == r.PathValue("node") && p.Deployment.NodeID != contracts.LocalNodeID {
					projects = append(projects, map[string]string{"id": p.ID, "slug": p.Slug})
				}
			}
			nodeResponse(w, http.StatusOK, map[string]any{"projects": projects}, err)
		})
	}
	admin := ProtectAPI(options.Auth, protected)
	public.Handle("/api/nodes", admin)
	public.Handle("/api/nodes/", admin)
	protected.HandleFunc("GET /api/nodes", func(w http.ResponseWriter, r *http.Request) {
		list, err := service.List(r.Context())
		nodeResponse(w, http.StatusOK, map[string]any{"nodes": list}, err)
	})
	protected.HandleFunc("POST /api/nodes/invitations", func(w http.ResponseWriter, r *http.Request) {
		var input nodes.Registration
		if !nodeInput(w, r, &input) {
			return
		}
		invitation, err := service.Invite(r.Context(), input)
		nodeResponse(w, http.StatusCreated, invitation, err)
	})
	protected.HandleFunc("POST /api/nodes/{id}/rotate", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Generation  int64  `json:"generation"`
			Fingerprint string `json:"fingerprint"`
		}
		if !nodeInput(w, r, &input) {
			return
		}
		invitation, err := service.Rotate(r.Context(), r.PathValue("id"), input.Generation, input.Fingerprint)
		nodeResponse(w, http.StatusCreated, invitation, err)
	})
	for action, run := range map[string]func(context.Context, string, int64) error{"revoke": service.Revoke, "heartbeat": service.Heartbeat} {
		protected.HandleFunc("POST /api/nodes/{id}/"+action, func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				Generation int64 `json:"generation"`
			}
			if !nodeInput(w, r, &input) {
				return
			}
			nodeResponse(w, http.StatusNoContent, nil, run(r.Context(), r.PathValue("id"), input.Generation))
		})
	}
	protected.HandleFunc("GET /api/nodes/{id}/resources", func(w http.ResponseWriter, r *http.Request) {
		generation := nodeGeneration(r)
		result, err := service.Resources(r.Context(), r.PathValue("id"), generation)
		nodeResponse(w, http.StatusOK, result, err)
	})
	protected.HandleFunc("GET /api/nodes/{id}/ports/{port}", func(w http.ResponseWriter, r *http.Request) {
		generation := nodeGeneration(r)
		port, _ := strconv.Atoi(r.PathValue("port"))
		available, err := service.PortProbe(r.PathValue("id"), generation).AvailableContext(r.Context(), port)
		nodeResponse(w, http.StatusOK, contracts.HostPortAvailability{Port: port, Available: available}, err)
	})
}

func nodeGeneration(r *http.Request) int64 {
	values := r.URL.Query()["generation"]
	if len(values) != 1 {
		return 0
	}
	generation, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil || generation < 1 || strconv.FormatInt(generation, 10) != values[0] {
		return 0
	}
	return generation
}

func nodeInput(w http.ResponseWriter, r *http.Request, input any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := decodeJSON(w, r, input); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "Invalid node request")
		return false
	}
	return true
}

func nodeResponse(w http.ResponseWriter, status int, result any, err error) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case err == nil && status == http.StatusNoContent:
		w.WriteHeader(status)
	case err == nil:
		writeJSON(w, status, result)
	case errors.Is(err, nodes.ErrInvalid):
		writeError(w, http.StatusBadRequest, "INVALID_NODE", "Invalid node parameters")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "NODE_NOT_FOUND", "Node not found")
	case errors.Is(err, store.ErrNodeConflict):
		writeError(w, http.StatusConflict, "NODE_CONFLICT", "Node identity or generation conflict")
	default:
		writeError(w, http.StatusServiceUnavailable, "NODE_UNAVAILABLE", "Node unavailable")
	}
}
