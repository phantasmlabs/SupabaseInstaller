package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"supabase-manager/apps/manager/internal/authadmin"
)

func (handlers projectHandlers) listUsers(response http.ResponseWriter, request *http.Request) {
	if handlers.options.AuthAdmin == nil {
		writeError(response, http.StatusServiceUnavailable, "AUTH_ADMIN_UNAVAILABLE", "Authentication administration is unavailable")
		return
	}
	page := 1
	if raw := request.URL.Query().Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100000 {
			writeError(response, 400, "INVALID_PAGE", "Invalid user page")
			return
		}
		page = n
	}
	response.Header().Set("Cache-Control", "no-store")
	users, err := handlers.options.AuthAdmin.UsersPage(request.Context(), request.PathValue("id"), request.URL.Query().Get("search"), page)
	if err != nil {
		writeAuthAdminError(response, err)
		return
	}
	writeJSON(response, http.StatusOK, map[string]any{"users": users})
}

func (handlers projectHandlers) createUser(response http.ResponseWriter, request *http.Request) {
	if handlers.options.AuthAdmin == nil {
		writeError(response, http.StatusServiceUnavailable, "AUTH_ADMIN_UNAVAILABLE", "Authentication administration is unavailable")
		return
	}
	var input authadmin.CreateUserInput
	if err := decodeJSON(response, request, &input); err != nil || strings.TrimSpace(input.Email) == "" || strings.TrimSpace(input.Password) == "" {
		writeError(response, http.StatusBadRequest, "INVALID_USER", "Email and password are required")
		return
	}
	user, err := handlers.options.AuthAdmin.CreateUser(request.Context(), request.PathValue("id"), input)
	if err != nil {
		writeAuthAdminError(response, err)
		return
	}
	writeJSON(response, http.StatusCreated, user)
}

func (handlers projectHandlers) inviteUser(response http.ResponseWriter, request *http.Request) {
	if handlers.options.AuthAdmin == nil {
		writeError(response, http.StatusServiceUnavailable, "AUTH_ADMIN_UNAVAILABLE", "Authentication administration is unavailable")
		return
	}
	var input authadmin.InviteUserInput
	if err := decodeJSON(response, request, &input); err != nil || strings.TrimSpace(input.Email) == "" {
		writeError(response, http.StatusBadRequest, "INVALID_INVITATION", "Email is required")
		return
	}
	user, err := handlers.options.AuthAdmin.InviteUser(request.Context(), request.PathValue("id"), input)
	if err != nil {
		writeAuthAdminError(response, err)
		return
	}
	writeJSON(response, http.StatusCreated, user)
}

func (handlers projectHandlers) listOAuthApps(response http.ResponseWriter, request *http.Request) {
	if handlers.options.AuthAdmin == nil {
		writeError(response, http.StatusServiceUnavailable, "AUTH_ADMIN_UNAVAILABLE", "Authentication administration is unavailable")
		return
	}
	clients, err := handlers.options.AuthAdmin.ListOAuthClients(request.Context(), request.PathValue("id"))
	if err != nil {
		writeAuthAdminError(response, err)
		return
	}
	writeJSON(response, http.StatusOK, map[string]any{"clients": clients})
}

func (handlers projectHandlers) createOAuthApp(response http.ResponseWriter, request *http.Request) {
	if handlers.options.AuthAdmin == nil {
		writeError(response, http.StatusServiceUnavailable, "AUTH_ADMIN_UNAVAILABLE", "Authentication administration is unavailable")
		return
	}
	var input authadmin.CreateOAuthClientInput
	if err := decodeJSON(response, request, &input); err != nil || strings.TrimSpace(input.Name) == "" || len(input.RedirectURIs) == 0 {
		writeError(response, http.StatusBadRequest, "INVALID_OAUTH_APP", "Name and at least one redirect URI are required")
		return
	}
	client, err := handlers.options.AuthAdmin.CreateOAuthClient(request.Context(), request.PathValue("id"), input)
	if err != nil {
		writeAuthAdminError(response, err)
		return
	}
	writeJSON(response, http.StatusCreated, client)
}

func writeAuthAdminError(response http.ResponseWriter, err error) {
	if writeDeploymentError(response, err) {
		return
	}
	var admin *authadmin.Error
	if errors.As(err, &admin) {
		writeError(response, admin.Status, admin.Code, admin.Message)
		return
	}
	writeError(response, http.StatusBadGateway, "AUTH_ADMIN_REQUEST_FAILED", "Authentication administration request failed")
}

func (handlers projectHandlers) social(response http.ResponseWriter, request *http.Request) {
	handlers.socialSettings(response, request, false)
}

func (handlers projectHandlers) haSocial(response http.ResponseWriter, request *http.Request) {
	handlers.socialSettings(response, request, true)
}

func (handlers projectHandlers) socialSettings(response http.ResponseWriter, request *http.Request, ha bool) {
	service := handlers.options.AuthAdmin
	if service == nil {
		writeError(response, 503, "AUTH_ADMIN_UNAVAILABLE", "Authentication administration is unavailable")
		return
	}
	var input *authadmin.SocialInput
	if request.Method == http.MethodPut {
		input = &authadmin.SocialInput{}
		if err := decodeJSON(response, request, input); err != nil {
			writeError(response, 400, "INVALID_REQUEST", "Invalid provider settings")
			return
		}
	}
	id := request.PathValue("id")
	if ha {
		if !reservationID.MatchString(id) {
			writeError(response, 400, "INVALID_HA_REQUEST", "Invalid HA identity")
			return
		}
		id = "ha." + id
	} else if strings.HasPrefix(id, "ha.") {
		http.NotFound(response, request)
		return
	}
	status, err := service.Social(request.Context(), id, request.PathValue("provider"), input)
	if err != nil {
		writeAuthAdminError(response, err)
		return
	}
	response.Header().Set("Cache-Control", "no-store")
	writeJSON(response, 200, status)
}

func (h projectHandlers) loginReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s := h.options.AuthAdmin; s != nil {
		report, err := s.LoginReport(r.Context(), r.PathValue("id"))
		if err == nil && report.Valid() {
			writeJSON(w, 200, report)
			return
		}
	}
	writeError(w, 503, "LOGIN_REPORT_UNAVAILABLE", "Login report unavailable")
}
