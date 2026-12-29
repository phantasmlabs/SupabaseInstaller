// Package authadmin proxies narrowly scoped project GoTrue Admin APIs.
package authadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"supabase-manager/apps/manager/internal/deployment"
	"supabase-manager/apps/manager/internal/nodes"
	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
)

type User struct {
	ID           string         `json:"id"`
	Email        string         `json:"email"`
	Phone        string         `json:"phone"`
	CreatedAt    string         `json:"created_at"`
	LastSignIn   string         `json:"last_sign_in_at"`
	UserMetadata map[string]any `json:"user_metadata"`
	Identities   []Identity     `json:"identities"`
}

type Identity struct {
	CreatedAt  string `json:"created_at"`
	LastSignIn string `json:"last_sign_in_at"`
	Provider   string `json:"provider"`
}

type OAuthClient struct {
	ClientID                string   `json:"client_id"`
	Name                    string   `json:"name"`
	RedirectURIs            []string `json:"redirect_uris"`
	ClientType              string   `json:"client_type"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	CreatedAt               string   `json:"created_at"`
}

type CreateUserInput struct {
	Email        string `json:"email"`
	Password     string `json:"password"`
	EmailConfirm bool   `json:"email_confirm"`
}

type InviteUserInput struct {
	Email string `json:"email"`
}

type CreateOAuthClientInput struct {
	Name                    string   `json:"name"`
	RedirectURIs            []string `json:"redirect_uris"`
	ClientType              string   `json:"client_type"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type GatewayURL func(contracts.NetworkConfig) string

type Service struct {
	LocalAdminDir    string
	Reporter         LoginReporter
	SocialOrigin     string
	ProjectSocial    bool
	SocialHA         *HAConnection
	K3sSingleGateway bool
	k3s              *k3sConnection
	SocialReady      func(context.Context) int
	socialWrite      sync.Mutex
	Nodes            *nodes.Service
	store            *store.Store
	cipher           *managersecrets.Cipher
	http             *http.Client
	gateway          GatewayURL
}

func New(database *store.Store, cipher *managersecrets.Cipher, client *http.Client, gateway GatewayURL) *Service {
	if client == nil {
		client = http.DefaultClient
	}
	if gateway == nil {
		gateway = GatewayAtHost("host.docker.internal")
	}
	return &Service{store: database, cipher: cipher, http: client, gateway: gateway}
}

func GatewayAtHost(host string) GatewayURL {
	return func(network contracts.NetworkConfig) string {
		return "http://" + host + ":" + strconv.Itoa(network.APIPort) + "/auth/v1"
	}
}

func (s *Service) ListUsers(ctx context.Context, projectID, search string) ([]User, error) {
	return s.UsersPage(ctx, projectID, search, 1)
}

func (s *Service) UsersPage(ctx context.Context, projectID, search string, page int) ([]User, error) {
	query := url.Values{"page": {strconv.Itoa(page)}, "per_page": {"100"}}
	var response struct {
		Users []struct {
			User
			AppMetadata struct {
				Provider  string   `json:"provider"`
				Providers []string `json:"providers"`
			} `json:"app_metadata"`
		} `json:"users"`
	}
	if err := s.request(ctx, projectID, http.MethodGet, "/admin/users?"+query.Encode(), nil, &response); err != nil {
		return nil, err
	}
	needle := strings.ToLower(strings.TrimSpace(search))
	filtered := make([]User, 0, len(response.Users))
	for _, row := range response.Users {
		user := row.User
		// GoTrue's paginated admin response may omit the identity rows even
		// though app_metadata lists the linked providers. Leave dates unknown.
		if len(user.Identities) == 0 {
			providers := row.AppMetadata.Providers
			if len(providers) == 0 && row.AppMetadata.Provider != "" {
				providers = []string{row.AppMetadata.Provider}
			}
			for _, provider := range providers {
				if provider != "" {
					user.Identities = append(user.Identities, Identity{Provider: provider})
				}
			}
		}
		if needle == "" || strings.Contains(strings.ToLower(user.ID), needle) || strings.Contains(strings.ToLower(user.Email), needle) || strings.Contains(strings.ToLower(user.Phone), needle) {
			filtered = append(filtered, user)
		}
	}
	return filtered, nil
}

func (s *Service) CreateUser(ctx context.Context, projectID string, input CreateUserInput) (User, error) {
	var user User
	err := s.request(ctx, projectID, http.MethodPost, "/admin/users", input, &user)
	return user, err
}

func (s *Service) InviteUser(ctx context.Context, projectID string, input InviteUserInput) (User, error) {
	var user User
	err := s.request(ctx, projectID, http.MethodPost, "/admin/invite", input, &user)
	return user, err
}

func (s *Service) ListOAuthClients(ctx context.Context, projectID string) ([]OAuthClient, error) {
	var response struct {
		Clients []OAuthClient `json:"clients"`
	}
	if err := s.request(ctx, projectID, http.MethodGet, "/admin/oauth/clients?page=1&per_page=100", nil, &response); err != nil {
		return nil, err
	}
	return response.Clients, nil
}

func (s *Service) CreateOAuthClient(ctx context.Context, projectID string, input CreateOAuthClientInput) (OAuthClient, error) {
	var client OAuthClient
	err := s.request(ctx, projectID, http.MethodPost, "/admin/oauth/clients", input, &client)
	return client, err
}

type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func (s *Service) request(ctx context.Context, projectID, method, path string, input, output any) error {
	if strings.HasPrefix(projectID, "ha.") {
		if path == "/admin/invite" {
			path = "/invite"
		}
		return s.socialRequest(ctx, projectID, method, path, input, output)
	}
	if s.store == nil || s.cipher == nil {
		return &Error{Status: http.StatusServiceUnavailable, Code: "AUTH_ADMIN_UNAVAILABLE", Message: "Authentication administration is unavailable"}
	}
	snapshot, err := s.store.GetConfiguration(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return &Error{Status: http.StatusNotFound, Code: "PROJECT_NOT_FOUND", Message: "Server was not found"}
	}
	if err != nil {
		return &Error{Status: http.StatusInternalServerError, Code: "CONFIGURATION_GET_FAILED", Message: "Unable to read server configuration"}
	}
	ctx, route, err := deployment.Resolve(ctx, s.store, s.Nodes, projectID, "")
	if err != nil {
		return err
	}
	if !snapshot.Configuration.Services.Auth || snapshot.Configuration.Network.APIPort == 0 {
		return &Error{Status: http.StatusServiceUnavailable, Code: "AUTH_UNAVAILABLE", Message: "Authentication is not running for this server"}
	}
	client, origin := s.http, ""
	var key []byte
	if route.Client != nil {
		client = route.Auth
		origin = nodes.RemoteOrigin + nodeapi.AuthPrefix
	} else {
		origin = strings.TrimRight(s.gateway(snapshot.Configuration.Network), "/")
		if s.LocalAdminDir != "" {
			client, err = localAdminClient(s.LocalAdminDir, route.Target.Slug, snapshot.Configuration.Network.APIPort)
			if err != nil {
				return err
			}
			origin = "http://localhost/auth/v1"
		}
		envelope, err := s.store.GetSecret(ctx, projectID, "service-role-key")
		if err != nil {
			return &Error{Status: http.StatusServiceUnavailable, Code: "AUTH_ADMIN_UNAVAILABLE", Message: "Server administrator credentials are unavailable"}
		}
		key, err = s.cipher.Decrypt(projectID, "service-role-key", envelope)
		if err != nil {
			return &Error{Status: http.StatusInternalServerError, Code: "AUTH_ADMIN_UNAVAILABLE", Message: "Server administrator credentials are unavailable"}
		}
	}
	return adminRequest(ctx, client, origin, key, method, path, input, output)
}

func adminRequest(ctx context.Context, client *http.Client, origin string, key []byte, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return &Error{Status: http.StatusBadRequest, Code: "INVALID_REQUEST", Message: "Authentication request is invalid"}
		}
		body = bytes.NewReader(payload)
	}
	request, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return &Error{Status: http.StatusInternalServerError, Code: "AUTH_ADMIN_UNAVAILABLE", Message: "Authentication service is unavailable"}
	}
	if len(key) > 0 {
		request.Header.Set("Authorization", "Bearer "+string(key))
		request.Header.Set("apikey", string(key))
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return &Error{Status: http.StatusServiceUnavailable, Code: "AUTH_UNAVAILABLE", Message: "Authentication service is unavailable"}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		code, message := "AUTH_ADMIN_REQUEST_FAILED", "Authentication administration request failed"
		if strings.Contains(path, "/admin/oauth/") && response.StatusCode == http.StatusNotFound {
			code, message = "OAUTH_SERVER_DISABLED", "OAuth Server is disabled for this server"
		}
		return &Error{Status: response.StatusCode, Code: code, Message: message}
	}
	if output != nil && response.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(output); err != nil {
			return fmt.Errorf("decode GoTrue admin response: %w", err)
		}
	}
	return nil
}

type LoginReporter interface {
	LoginReport(context.Context, string) (contracts.LoginReport, error)
}

func (s *Service) LoginReport(ctx context.Context, id string) (contracts.LoginReport, error) {
	ctx, route, err := deployment.Resolve(ctx, s.store, s.Nodes, id, "")
	if err != nil {
		return contracts.LoginReport{}, err
	}
	client := s.Reporter
	if route.Client != nil {
		client = route.Client
	}
	if client == nil {
		return contracts.LoginReport{}, errors.New("login report unavailable")
	}
	return client.LoginReport(ctx, route.Target.Slug)
}
