package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/internal/contracts"
)

const SessionCookieName = "supabase_manager_session"

type AuthOptions struct {
	Service         *auth.Service
	PublicOrigin    string
	SecureCookies   bool
	clusterEdition  bool
	haPreflight     bool
	elastic         bool
	compute         bool
	aliyun          bool
	sshDeploy       bool
	projectServers  bool
	projectCommands *bool
	k3sSocial       map[string]string
}

type authHandlers struct {
	options AuthOptions
}

func RegisterAuthRoutes(mux *http.ServeMux, options AuthOptions) {
	handlers := authHandlers{options: options}
	mux.HandleFunc("GET /api/setup/status", handlers.setupStatus)
	mux.Handle("POST /api/setup", handlers.sameOrigin(http.HandlerFunc(handlers.setup)))
	mux.Handle("POST /api/session", handlers.sameOrigin(http.HandlerFunc(handlers.login)))
	mux.HandleFunc("GET /api/session", handlers.session)
	mux.Handle("DELETE /api/session", handlers.sameOrigin(http.HandlerFunc(handlers.logout)))
}

func (h authHandlers) setupStatus(response http.ResponseWriter, request *http.Request) {
	required, err := h.options.Service.SetupRequired(request.Context())
	if err != nil {
		writeError(response, http.StatusInternalServerError, "INTERNAL", "Unable to read setup status")
		return
	}
	writeJSON(response, http.StatusOK, contracts.SetupStatusResponse{Required: required})
}

func (h authHandlers) setup(response http.ResponseWriter, request *http.Request) {
	var input contracts.SetupRequest
	if err := decodeJSON(response, request, &input); err != nil {
		writeError(response, http.StatusBadRequest, "INVALID_JSON", "Request body is invalid")
		return
	}
	result, err := h.options.Service.Bootstrap(request.Context(), input.Username, input.Password)
	switch {
	case errors.Is(err, auth.ErrAlreadyBootstrapped):
		writeError(response, http.StatusConflict, "ALREADY_BOOTSTRAPPED", "Manager setup has already completed")
	case err != nil:
		writeError(response, http.StatusUnprocessableEntity, "INVALID_SETUP", err.Error())
	default:
		writeJSON(response, http.StatusCreated, contracts.SetupResponse{RecoveryCodes: result.RecoveryCodes})
	}
}

func (h authHandlers) login(response http.ResponseWriter, request *http.Request) {
	var input contracts.LoginRequest
	if err := decodeJSON(response, request, &input); err != nil {
		writeError(response, http.StatusBadRequest, "INVALID_JSON", "Request body is invalid")
		return
	}
	session, err := h.options.Service.LoginFactor(request.Context(), input.Username, input.Password, input.Code)
	if err != nil {
		writeError(response, http.StatusUnauthorized, "INVALID_CREDENTIALS", "Check your username, password and authenticator code")
		return
	}
	h.setSessionCookie(response, session.Token, session.ExpiresAt)
	identity, err := h.options.Service.Authenticate(request.Context(), session.Token)
	if err != nil {
		writeError(response, http.StatusInternalServerError, "SESSION_FAILED", "Unable to create session")
		return
	}
	writeJSON(response, http.StatusCreated, contracts.SessionResponse{
		Role: identity.Role, MFA: identity.MFA, Username: identity.Username, MustChangePassword: identity.MustChangePassword, CSRFToken: session.CSRFToken,
	})
}

func (h authHandlers) session(response http.ResponseWriter, request *http.Request) {
	token, ok := sessionToken(request)
	if !ok {
		writeError(response, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication is required")
		return
	}
	identity, err := h.options.Service.Authenticate(request.Context(), token)
	if err != nil {
		writeError(response, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication is required")
		return
	}
	csrf, err := h.options.Service.RefreshCSRF(request.Context(), token)
	if err != nil {
		writeError(response, http.StatusInternalServerError, "SESSION_FAILED", "Unable to refresh session")
		return
	}
	if identity.Role != "admin" {
		writeJSON(response, 200, contracts.SessionResponse{Role: identity.Role, MFA: identity.MFA, Username: identity.Username, MustChangePassword: identity.MustChangePassword, CSRFToken: csrf})
		return
	}
	writeJSON(response, http.StatusOK, struct {
		contracts.SessionResponse
		Compute         bool              `json:"compute,omitempty"`
		ProjectServers  bool              `json:"projectServers,omitempty"`
		ProjectCommands *bool             `json:"projectCommands,omitempty"`
		SSHDeploy       bool              `json:"sshDeploy,omitempty"`
		Aliyun          bool              `json:"aliyun,omitempty"`
		K3sSocial       map[string]string `json:"k3sSocial,omitempty"`
		Elastic         bool              `json:"elastic,omitempty"`
		HAPreflight     bool              `json:"haPreflight,omitempty"`
		ClusterEdition  bool              `json:"clusterEdition,omitempty"`
	}{
		SessionResponse: contracts.SessionResponse{Role: identity.Role, MFA: identity.MFA, Username: identity.Username, MustChangePassword: identity.MustChangePassword, CSRFToken: csrf},
		K3sSocial:       h.options.k3sSocial,
		ProjectCommands: h.options.projectCommands,
		Aliyun:          h.options.aliyun, SSHDeploy: h.options.sshDeploy, ProjectServers: h.options.projectServers,
		ClusterEdition: h.options.clusterEdition,
		HAPreflight:    h.options.haPreflight, Elastic: h.options.elastic, Compute: h.options.compute,
	})
}

func (h authHandlers) logout(response http.ResponseWriter, request *http.Request) {
	token, ok := sessionToken(request)
	if ok {
		if err := h.options.Service.ValidateCSRF(request.Context(), token, request.Header.Get("X-CSRF-Token")); err != nil {
			writeError(response, http.StatusForbidden, "INVALID_CSRF", "CSRF validation failed")
			return
		}
		_ = h.options.Service.Logout(request.Context(), token)
	}
	h.setSessionCookie(response, "", time.Unix(0, 0))
	response.WriteHeader(http.StatusNoContent)
}

func (h authHandlers) setSessionCookie(response http.ResponseWriter, token string, expiresAt time.Time) {
	http.SetCookie(response, &http.Cookie{
		Name: SessionCookieName, Value: token, Path: "/", Expires: expiresAt,
		MaxAge: maxAge(expiresAt), HttpOnly: true, Secure: h.options.SecureCookies, SameSite: http.SameSiteStrictMode,
	})
}

func maxAge(expiresAt time.Time) int {
	seconds := int(time.Until(expiresAt).Seconds())
	if seconds < 0 {
		return -1
	}
	return seconds
}

func sessionToken(request *http.Request) (string, bool) {
	cookie, err := request.Cookie(SessionCookieName)
	return func() string {
		if err != nil {
			return ""
		}
		return cookie.Value
	}(), err == nil && cookie.Value != ""
}

func decodeJSON(response http.ResponseWriter, request *http.Request, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(response, request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request contains multiple JSON values")
		}
		return err
	}
	return nil
}

func writeJSON(response http.ResponseWriter, status int, payload any) {
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	_ = json.NewEncoder(response).Encode(payload)
}

func writeError(response http.ResponseWriter, status int, code, message string) {
	if w, ok := response.(*auditWriter); ok {
		switch code {
		case "JOIN_OFFLINE", "JOIN_BLOCKED", "DRAIN_BLOCKED", "ESS_BLOCKED", "LIFECYCLE_BLOCKED", "RELEASE_BLOCKED", "ENTRY_BLOCKED", "RECENT_AUTH_REQUIRED", "CLUSTER_UNAVAILABLE", "READ_ONLY", "REVOKE_FAILED":
			w.code = code
		}
	}
	writeJSON(response, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
