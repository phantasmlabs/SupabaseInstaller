package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/configuration"

	"supabase-manager/apps/manager/internal/install"
	"supabase-manager/apps/manager/internal/lifecycle"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type Installer interface {
	CreateOperation(ctx context.Context, projectID string) (operation.Operation, error)
	Run(ctx context.Context, project contracts.Project, operation operation.Operation) (operation.Operation, error)
}

// ProjectInspector is the live runtime health boundary. Project health is
// persisted for fast reads, but Docker can be restarted outside Manager; API
// reads therefore refresh the displayed health from Provisioner when present.
type ProjectInspector interface {
	Inspect(ctx context.Context, request contracts.InspectProjectRequest) (contracts.InspectProjectResponse, error)
}

type ManagedTLSStager interface {
	StageManagedTLS(context.Context, contracts.StageManagedTLSRequest) (contracts.StageManagedTLSResponse, error)
}

type LifecycleManager interface {
	Queue(ctx context.Context, project contracts.Project, action lifecycle.Action, confirmation string) (operation.Operation, error)
	Run(ctx context.Context, project contracts.Project, action lifecycle.Action, operation operation.Operation) (operation.Operation, error)
	ForceDelete(ctx context.Context, project contracts.Project, action lifecycle.Action, confirmation string) error
}

type ProjectOptions struct {
	Preserved     map[string]bool
	Projects      *project.Service
	AuthAdmin     *authadmin.Service
	Installer     Installer
	Inspector     ProjectInspector
	Lifecycle     LifecycleManager
	Configuration *configuration.Orchestrator
	ManagedTLS    ManagedTLSStager
}

type projectHandlers struct {
	options ProjectOptions
}

func RegisterProjectRoutes(mux *http.ServeMux, options ProjectOptions) {
	handlers := projectHandlers{options: options}
	mux.HandleFunc("POST /api/projects", handlers.create)
	mux.HandleFunc("GET /api/projects", handlers.list)
	mux.HandleFunc("GET /api/projects/{id}", handlers.get)
	mux.HandleFunc("GET /api/projects/{id}/auth/social/{provider}", handlers.social)
	mux.HandleFunc("PUT /api/projects/{id}/auth/social/{provider}", handlers.social)
	mux.HandleFunc("GET /api/projects/{id}/auth/login-report", handlers.loginReport)
	mux.HandleFunc("GET /api/projects/{id}/auth/users", handlers.listUsers)
	mux.HandleFunc("POST /api/projects/{id}/auth/users", handlers.createUser)
	mux.HandleFunc("POST /api/projects/{id}/auth/users/invite", handlers.inviteUser)
	mux.HandleFunc("GET /api/projects/{id}/auth/oauth-apps", handlers.listOAuthApps)
	mux.HandleFunc("POST /api/projects/{id}/auth/oauth-apps", handlers.createOAuthApp)
	mux.HandleFunc("POST /api/projects/{id}/start", handlers.lifecycle(lifecycle.ActionStart))
	mux.HandleFunc("POST /api/projects/{id}/stop", handlers.lifecycle(lifecycle.ActionStop))
	mux.HandleFunc("POST /api/projects/{id}/restart", handlers.lifecycle(lifecycle.ActionRestart))
	mux.HandleFunc("POST /api/projects/{id}/retry", handlers.retry)
	mux.HandleFunc("POST /api/projects/{id}/rollback", handlers.lifecycle(lifecycle.ActionDeleteRuntime))
	mux.HandleFunc("DELETE /api/projects/{id}", handlers.delete)
}

func (handlers projectHandlers) retry(response http.ResponseWriter, request *http.Request) {
	found, ok := getStandaloneProject(response, request, handlers.options.Projects)
	if !ok {
		return
	}
	retryOperation, err := handlers.options.Installer.CreateOperation(request.Context(), found.ID)
	if err != nil {
		if writeDeploymentError(response, err) {
			return
		}
		writeError(response, http.StatusInternalServerError, "OPERATION_CREATE_FAILED", "Unable to create retry operation")
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
		defer cancel()
		if _, runErr := handlers.options.Installer.Run(ctx, found, retryOperation); runErr != nil {
			// The durable operation remains the source of truth for the UI, but
			// a structured record is essential when a retry fails before an
			// operator can open its detail panel.
			slog.Error("project retry failed", "project_id", found.ID, "operation_id", retryOperation.ID, "error", runErr)
		}
	}()
	writeJSON(response, http.StatusAccepted, map[string]string{"projectId": found.ID, "operationId": retryOperation.ID})
}

func (handlers projectHandlers) lifecycle(action lifecycle.Action) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		handlers.queueLifecycle(response, request, action, "")
	}
}

func (handlers projectHandlers) delete(response http.ResponseWriter, request *http.Request) {
	var input struct {
		Mode         string `json:"mode"`
		Confirmation string `json:"confirmation"`
	}
	if err := decodeJSON(response, request, &input); err != nil {
		writeError(response, http.StatusBadRequest, "INVALID_JSON", "Request body is invalid")
		return
	}
	action := lifecycle.ActionDeleteRuntime
	if input.Mode == "data" {
		action = lifecycle.ActionDeleteData
	} else if input.Mode != "runtime" {
		writeError(response, http.StatusUnprocessableEntity, "INVALID_DELETE_MODE", "Delete mode must be runtime or data")
		return
	}
	if handlers.options.Lifecycle == nil {
		writeError(response, http.StatusServiceUnavailable, "LIFECYCLE_UNAVAILABLE", "Server lifecycle is unavailable")
		return
	}
	found, ok := getStandaloneProject(response, request, handlers.options.Projects)
	if !ok {
		return
	}
	if err := handlers.options.Lifecycle.ForceDelete(request.Context(), found, action, input.Confirmation); err != nil {
		if writeDeploymentError(response, err) {
			return
		}
		writeError(response, http.StatusUnprocessableEntity, "DELETE_FAILED", err.Error())
		return
	}
	response.WriteHeader(http.StatusNoContent)
}

func (handlers projectHandlers) queueLifecycle(response http.ResponseWriter, request *http.Request, action lifecycle.Action, confirmation string) {
	if handlers.options.Lifecycle == nil {
		writeError(response, http.StatusServiceUnavailable, "LIFECYCLE_UNAVAILABLE", "Server lifecycle is unavailable")
		return
	}
	found, ok := getStandaloneProject(response, request, handlers.options.Projects)
	if !ok {
		return
	}
	queued, err := handlers.options.Lifecycle.Queue(request.Context(), found, action, confirmation)
	if err != nil {
		if writeDeploymentError(response, err) {
			return
		}
		writeError(response, http.StatusUnprocessableEntity, "INVALID_LIFECYCLE", err.Error())
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		_, _ = handlers.options.Lifecycle.Run(ctx, found, action, queued)
	}()
	writeJSON(response, http.StatusAccepted, map[string]string{"projectId": found.ID, "operationId": queued.ID})
}

func (handlers projectHandlers) create(response http.ResponseWriter, request *http.Request) {
	draft, tlsInput, err := decodeCreateProject(response, request)
	if err != nil {
		writeError(response, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	var target store.Target
	stager := handlers.options.ManagedTLS
	if nodeID := request.PathValue("node"); nodeID != "" {
		if err := project.ValidateDraft(draft); err != nil {
			if !writeDeploymentError(response, err) {
				writeError(response, http.StatusUnprocessableEntity, "INVALID_PROJECT", err.Error())
			}
			return
		}
		selected, remote, routeErr := handlers.options.Projects.CreationTarget(request.Context(), nodeID, nodeGeneration(request), draft.Slug)
		if routeErr != nil {
			if !writeDeploymentError(response, routeErr) {
				writeError(response, http.StatusServiceUnavailable, "NODE_UNAVAILABLE", "Target node unavailable")
			}
			return
		}
		target = selected
		stager = remote.Client
		if !remote.ManagedTLS && (tlsInput != nil || draft.Configuration.Network.ManagedTLS != nil) {
			writeDeploymentError(response, contracts.ErrDeploymentUnavailable)
			return
		}
	}
	if tlsInput != nil {
		// TLS staging writes host files. Reject the draft first, just as
		// Service.Create does before persisting an ordinary JSON request.
		if err := project.ValidateDraft(draft); err != nil {
			if !writeDeploymentError(response, err) {
				writeError(response, http.StatusUnprocessableEntity, "INVALID_PROJECT", err.Error())
			}
			return
		}
		if stager == nil {
			writeError(response, http.StatusServiceUnavailable, "MANAGED_TLS_UNAVAILABLE", "Managed TLS is unavailable")
			return
		}
		staged, stageErr := stager.StageManagedTLS(request.Context(), *tlsInput)
		if stageErr != nil {
			writeError(response, http.StatusUnprocessableEntity, "TLS_STAGE_FAILED", "Unable to stage the TLS certificate")
			return
		}
		draft.Configuration.Network.ManagedTLS = &staged.ManagedTLSConfig
	}
	var created contracts.Project
	if target.NodeGeneration != 0 {
		created, err = handlers.options.Projects.CreateOnNode(request.Context(), draft, target)
		target.ProjectID = created.ID
		request = request.WithContext(store.WithTarget(request.Context(), target))
	} else {
		created, err = handlers.options.Projects.Create(request.Context(), draft)
	}
	if writeDeploymentError(response, err) {
		return
	}
	switch {
	case errors.Is(err, project.ErrConflict):
		writeError(response, http.StatusConflict, "PROJECT_CONFLICT", "Server slug or domain already exists")
		return
	case err != nil:
		writeError(response, http.StatusUnprocessableEntity, "INVALID_PROJECT", err.Error())
		return
	}
	installOperation, err := handlers.options.Installer.CreateOperation(request.Context(), created.ID)
	if err != nil {
		if writeDeploymentError(response, err) {
			return
		}
		writeError(response, http.StatusInternalServerError, "OPERATION_CREATE_FAILED", "Unable to create installation operation")
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
		defer cancel()
		_, _ = handlers.options.Installer.Run(ctx, created, installOperation)
	}()
	writeJSON(response, http.StatusAccepted, map[string]string{"projectId": created.ID, "operationId": installOperation.ID})
}

const maxManagedTLSUploadBytes = 2 << 20

func decodeCreateProject(response http.ResponseWriter, request *http.Request) (contracts.ProjectDraft, *contracts.StageManagedTLSRequest, error) {
	mediaType, _, _ := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" {
		var draft contracts.ProjectDraft
		if err := decodeStrictJSON(http.MaxBytesReader(response, request.Body, maxManagedTLSUploadBytes), &draft); err != nil {
			return contracts.ProjectDraft{}, nil, fmt.Errorf("request body is invalid")
		}
		return draft, nil, nil
	}
	request.Body = http.MaxBytesReader(response, request.Body, maxManagedTLSUploadBytes)
	if err := request.ParseMultipartForm(maxManagedTLSUploadBytes); err != nil {
		return contracts.ProjectDraft{}, nil, fmt.Errorf("multipart request is invalid or too large")
	}
	var draft contracts.ProjectDraft
	drafts := request.MultipartForm.Value["draft"]
	if len(drafts) != 1 || decodeStrictJSON(strings.NewReader(drafts[0]), &draft) != nil {
		return contracts.ProjectDraft{}, nil, fmt.Errorf("project draft is invalid")
	}
	certificate, certificatePresent, err := multipartFileBytes(request, "certificate")
	if err != nil {
		return contracts.ProjectDraft{}, nil, err
	}
	privateKey, keyPresent, err := multipartFileBytes(request, "privateKey")
	if err != nil {
		return contracts.ProjectDraft{}, nil, err
	}
	if !certificatePresent && !keyPresent {
		return draft, nil, nil
	}
	if !certificatePresent || !keyPresent {
		return contracts.ProjectDraft{}, nil, fmt.Errorf("certificate and private key must be uploaded together")
	}
	if draft.Configuration.Network.HTTPSMode != contracts.HTTPSModeExternal {
		return contracts.ProjectDraft{}, nil, fmt.Errorf("managed TLS requires external HTTPS mode")
	}
	parsed, err := url.Parse(draft.Configuration.General.SiteURL)
	if err != nil || parsed.Hostname() == "" {
		return contracts.ProjectDraft{}, nil, fmt.Errorf("site URL is required before uploading TLS")
	}
	return draft, &contracts.StageManagedTLSRequest{
		CertificateName: "cloudflare-origin", BaseDomain: parsed.Hostname(), CertificatePEM: certificate, PrivateKeyPEM: privateKey,
	}, nil
}

func multipartFileBytes(request *http.Request, field string) ([]byte, bool, error) {
	file, _, err := request.FormFile(field)
	if errors.Is(err, http.ErrMissingFile) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s upload is invalid", field)
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxManagedTLSUploadBytes+1))
	if err != nil || len(contents) > maxManagedTLSUploadBytes {
		return nil, false, fmt.Errorf("%s upload exceeds the size limit", field)
	}
	return contents, true, nil
}

func decodeStrictJSON(reader io.Reader, target any) error {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func (handlers projectHandlers) list(response http.ResponseWriter, request *http.Request) {
	projects, err := handlers.options.Projects.List(request.Context())
	if err != nil {
		writeError(response, http.StatusInternalServerError, "PROJECT_LIST_FAILED", "Unable to list servers")
		return
	}
	// The switcher needs no runtime state. Keep live health checks for
	// the dashboard and details, never synthesize health from this projection.
	if request.URL.Query().Get("view") == "names" {
		type name struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		names := make([]name, len(projects))
		for i, p := range projects {
			names[i] = name{ID: p.ID, Name: p.Name}
		}
		response.Header().Set("Cache-Control", "private, no-store")
		writeJSON(response, http.StatusOK, map[string]any{"projects": names})
		return
	}
	for index := range projects {
		if handlers.options.Preserved[projects[index].ID] {
			continue
		}
		// Remote health probes can wait on the network. The list uses the last
		// persisted health and node liveness only. Detail reads inspect the runtime.
		if projects[index].Deployment.ValidateLocal() == nil {
			projects[index] = handlers.refreshHealth(request.Context(), projects[index])
		} else if _, _, err := handlers.options.Projects.Resolve(request.Context(), projects[index]); err != nil {
			projects[index].Health = contracts.HealthUnknown
		}
	}
	writeJSON(response, http.StatusOK, map[string]any{"projects": projects})
}

func (handlers projectHandlers) get(response http.ResponseWriter, request *http.Request) {
	found, err := handlers.options.Projects.Get(request.Context(), request.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(response, http.StatusNotFound, "PROJECT_NOT_FOUND", "Server was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusInternalServerError, "PROJECT_GET_FAILED", "Unable to read server")
		return
	}
	found = handlers.refreshHealth(request.Context(), found)
	writeJSON(response, http.StatusOK, found)
}

func (handlers projectHandlers) refreshHealth(ctx context.Context, found contracts.Project) contracts.Project {
	ctx, route, err := handlers.options.Projects.Resolve(ctx, found)
	if err != nil {
		found.Health = contracts.HealthUnknown
		return found
	}
	inspector := handlers.options.Inspector
	if route.Client != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		inspector = route.Client
	}
	if inspector == nil || found.Status == contracts.ProjectStatusDraft || found.Status == contracts.ProjectStatusInstalling {
		return found
	}
	inspection, err := inspector.Inspect(ctx, contracts.InspectProjectRequest{
		ProjectID: found.ID, Slug: found.Slug, EnabledServices: install.EnabledComposeServices(found.Services),
	})
	if err != nil {
		if route.Client != nil {
			found.Health = contracts.HealthUnknown
		}
		return found
	}
	found.Health = inspection.Health
	return found
}
