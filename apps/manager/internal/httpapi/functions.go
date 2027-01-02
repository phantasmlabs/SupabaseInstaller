package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	managerfunctions "supabase-manager/apps/manager/internal/functions"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type FunctionsOptions struct {
	Service  *managerfunctions.Service
	Projects *project.Service
}

func RegisterFunctionsRoutes(mux *http.ServeMux, options FunctionsOptions) {
	if options.Service == nil || options.Projects == nil {
		return
	}
	h := functionHandlers{service: options.Service, projects: options.Projects}
	mux.HandleFunc("GET /api/projects/{id}/functions", h.list)
	mux.HandleFunc("GET /api/projects/{id}/functions/{name}/logs", h.logs)
	mux.HandleFunc("POST /api/projects/{id}/functions/logs/clear", h.clearLogs)
	mux.HandleFunc("POST /api/projects/{id}/workspace/cleanup", h.cleanWorkspace)
	mux.HandleFunc("POST /api/projects/{id}/functions/{name}", h.deploy)
	mux.HandleFunc("POST /api/projects/{id}/functions/{name}/deploy", h.deploy)
	mux.HandleFunc("POST /api/projects/{id}/functions/{name}/rollback", h.rollback)
	mux.HandleFunc("DELETE /api/projects/{id}/functions/{name}", h.delete)
}

func (h functionHandlers) logs(w http.ResponseWriter, r *http.Request) {
	p, ok := h.getProject(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	if contracts.ValidateFunctionName(name) != nil {
		writeError(w, http.StatusBadRequest, "INVALID_FUNCTION_NAME", "Function name is invalid")
		return
	}
	limit := 200
	var parseErr error
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, parseErr = strconv.Atoi(raw)
	}
	query := contracts.FunctionLogQuery{Limit: limit, Before: r.URL.Query().Get("before"), After: r.URL.Query().Get("after"), Level: r.URL.Query().Get("level"), Search: r.URL.Query().Get("search")}
	if parseErr != nil || contracts.ValidateFunctionLogQuery(query) != nil {
		writeError(w, http.StatusBadRequest, "INVALID_FUNCTION_LOG_QUERY", "Function log query is invalid")
		return
	}
	page, err := h.service.FunctionLogs(r.Context(), p, name, query)
	if err != nil {
		if writeDeploymentError(w, err) {
			return
		}
		var clientErr *provisioner.ClientError
		if errors.As(err, &clientErr) && (clientErr.Status == http.StatusNotFound || clientErr.Code == "FUNCTION_NOT_FOUND") {
			writeError(w, http.StatusNotFound, "FUNCTION_NOT_FOUND", "Function was not found")
			return
		}
		writeError(w, http.StatusBadGateway, "FUNCTION_LOGS_UNAVAILABLE", "Function logs are unavailable")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h functionHandlers) clearLogs(w http.ResponseWriter, r *http.Request) {
	p, ok := h.getProject(w, r)
	if !ok {
		return
	}
	result, err := h.service.ClearFunctionLogs(r.Context(), p)
	if writeDeploymentError(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "FUNCTION_LOG_CLEANUP_FAILED", "Unable to finish clearing logs. Make sure the project's function log collector is running and up to date.")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h functionHandlers) cleanWorkspace(w http.ResponseWriter, r *http.Request) {
	p, ok := h.getProject(w, r)
	if !ok {
		return
	}
	var options *contracts.WorkspaceCleanupOptions
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := decodeJSON(w, r, &options); err != nil || options == nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "Workspace cleanup settings are invalid")
		return
	}
	result, err := h.service.CleanWorkspace(r.Context(), p, *options)
	if writeDeploymentError(w, err) {
		return
	}
	var clientErr *provisioner.ClientError
	if errors.As(err, &clientErr) && clientErr.Status == http.StatusConflict {
		switch clientErr.Code {
		case "WORKSPACE_ROTATION", "WORKSPACE_ROTATION_PENDING":
			writeError(w, http.StatusConflict, clientErr.Code, "Database password rotation is unresolved. Check the rotation and database identity before cleaning.")
		case "WORKSPACE_BUSY":
			writeError(w, http.StatusConflict, clientErr.Code, "Another operation is modifying this project. Try again when it finishes.")
		case "TARGET_MISMATCH":
			writeError(w, http.StatusConflict, clientErr.Code, "The remote node could not verify the project target.")
		default:
			writeError(w, http.StatusConflict, "WORKSPACE_CONFLICT", "Unable to verify the project target for cleanup.")
		}
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "WORKSPACE_CLEANUP_FAILED", "Unable to clean the project workspace")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type functionHandlers struct {
	service  *managerfunctions.Service
	projects *project.Service
}

func (h functionHandlers) getProject(w http.ResponseWriter, r *http.Request) (contracts.Project, bool) {
	return getStandaloneProject(w, r, h.projects)
}

func (h functionHandlers) list(w http.ResponseWriter, r *http.Request) {
	p, ok := h.getProject(w, r)
	if !ok {
		return
	}
	items, err := h.service.List(r.Context(), p)
	if err != nil {
		if writeDeploymentError(w, err) {
			return
		}
		writeError(w, http.StatusBadGateway, "FUNCTIONS_LIST_FAILED", "Unable to list functions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"functions": items, "enabled": p.Services.Functions})
}

const maxFunctionUploadRequest = contracts.MaxFunctionArchiveBytes + (64 << 10)

func (h functionHandlers) deploy(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := contracts.ValidateFunctionName(name); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_FUNCTION_NAME", "Function name is invalid")
		return
	}
	p, ok := h.getProject(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFunctionUploadRequest)
	if err := r.ParseMultipartForm(contracts.MaxFunctionArchiveBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeFunctionUploadTooLarge(w)
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID_FUNCTION_ARCHIVE", "Upload a ZIP archive as multipart form data")
		return
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("archive")
	if err != nil {
		writeError(w, http.StatusBadRequest, "FUNCTION_ARCHIVE_REQUIRED", "Upload a ZIP archive in the archive field")
		return
	}
	defer file.Close()
	if header.Size > contracts.MaxFunctionArchiveBytes {
		writeFunctionUploadTooLarge(w)
		return
	}
	if !strings.EqualFold(filepath.Ext(header.Filename), ".zip") {
		writeError(w, http.StatusBadRequest, "FUNCTION_ARCHIVE_REQUIRED", "Upload a .zip archive")
		return
	}
	if filepath.Base(header.Filename) != name+".zip" {
		writeError(w, http.StatusUnprocessableEntity, "FUNCTION_ARCHIVE_NAME_MISMATCH", "ZIP filename must match the function name")
		return
	}
	queued, err := h.service.QueueDeploy(r.Context(), p, name, file)
	if err != nil {
		writeFunctionQueueError(w, err)
		return
	}
	h.runAsync(p, queued)
	writeJSON(w, http.StatusAccepted, map[string]string{"projectId": p.ID, "operationId": queued.ID})
}

func writeFunctionUploadTooLarge(w http.ResponseWriter) {
	writeError(w, http.StatusRequestEntityTooLarge, "FUNCTION_UPLOAD_TOO_LARGE", fmt.Sprintf("Function ZIP must be %d MiB or smaller", contracts.MaxFunctionArchiveMiB))
}

func (h functionHandlers) rollback(w http.ResponseWriter, r *http.Request) {
	p, ok := h.getProject(w, r)
	if !ok {
		return
	}
	queued, err := h.service.QueueRollback(r.Context(), p, r.PathValue("name"))
	if err != nil {
		writeFunctionQueueError(w, err)
		return
	}
	h.runAsync(p, queued)
	writeJSON(w, http.StatusAccepted, map[string]string{"projectId": p.ID, "operationId": queued.ID})
}

func (h functionHandlers) delete(w http.ResponseWriter, r *http.Request) {
	p, ok := h.getProject(w, r)
	if !ok {
		return
	}
	var input struct {
		Confirmation string `json:"confirmation"`
	}
	if err := decodeJSON(w, r, &input); err != nil || input.Confirmation != r.PathValue("name") {
		writeError(w, http.StatusBadRequest, "INVALID_CONFIRMATION", "Exact function name confirmation is required")
		return
	}
	queued, err := h.service.QueueDelete(r.Context(), p, r.PathValue("name"), input.Confirmation)
	if err != nil {
		writeFunctionQueueError(w, err)
		return
	}
	h.runAsync(p, queued)
	writeJSON(w, http.StatusAccepted, map[string]string{"projectId": p.ID, "operationId": queued.ID})
}

func (h functionHandlers) runAsync(p contracts.Project, queued operation.Operation) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
		defer cancel()
		_, _ = h.service.Run(ctx, p, queued)
	}()
}

func writeFunctionQueueError(w http.ResponseWriter, err error) {
	if writeDeploymentError(w, err) {
		return
	}
	if errors.Is(err, store.ErrConfigurationBusy) {
		writeError(w, http.StatusConflict, "FUNCTIONS_BUSY", "Another operation is active for this server")
		return
	}
	writeError(w, http.StatusUnprocessableEntity, "FUNCTION_OPERATION_INVALID", "Function operation could not be queued")
}
