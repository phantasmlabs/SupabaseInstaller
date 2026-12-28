package authadmin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/deployment"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

const providerPath = "/admin/custom-providers"

type SocialInput struct {
	contracts.SocialCredentials
	Enabled  bool   `json:"enabled"`
	Revision string `json:"revision"`
}

type SocialStatus struct {
	Activity        []SocialActivity `json:"activity"`
	Mode            string           `json:"mode"`
	CertificatesSet bool             `json:"certificatesSet"`
	Gateway         string           `json:"gateway"`
	AppID           string           `json:"appId"`
	Registered      bool             `json:"registered"`
	PublicKeySet    bool             `json:"publicKeySet"`
	SecretSet       bool             `json:"secretSet"`
	Enabled         bool             `json:"enabled"`
	Callback        string           `json:"callback"`
	ProjectURL      string           `json:"projectUrl"`
	LoginURL        string           `json:"loginUrl"`
	Revision        string           `json:"revision"`
	NeedsSync       bool             `json:"needsSync"`
}

func (s *Service) SocialConfig(ctx context.Context, id, provider string) (social.Config, error) {
	var c social.Config
	lookup := s.store.SocialLogin
	storageID := id
	if strings.HasPrefix(id, k3sPrefix) {
		if !s.k3sReady(ctx, id) {
			return c, errHAUnavailable
		}
		lookup = s.store.K3sSocialLogin
	} else if strings.HasPrefix(id, "ha.") {
		if !s.haSocialReady(ctx, id) {
			return c, errHAUnavailable
		}
		lookup = s.store.HASocialLogin
		storageID = s.SocialHA.ServerID
	}
	env, err := lookup(ctx, storageID, "social:"+provider)
	if err != nil {
		return c, err
	}
	data, err := s.cipher.Decrypt(id, "social:"+provider, env)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(data, &c); err != nil {
		return social.Config{}, err
	}
	if c.Provider != provider {
		return social.Config{}, errors.New("provider mismatch")
	}
	if c.Enabled && strings.HasPrefix(id, k3sPrefix) {
		c.Enabled = c.Base == s.socialBase(id, provider, "") && c.Redirect == s.k3s.binding.API+"/auth/v1/callback"
	} else if c.Enabled && strings.HasPrefix(id, "ha.") {
		c.Enabled = c.Base == s.socialBase(id, provider, "") && c.Redirect == s.SocialHA.API+"/auth/v1/callback"
	} else if c.Enabled {
		snap, err := s.store.GetConfiguration(ctx, id)
		if err != nil {
			return social.Config{}, err
		}
		domain := snap.Configuration.General.Domain
		if c.Base == "" || c.Base != s.socialBase(id, provider, domain) || c.Redirect != callback(domain) ||
			!snap.Configuration.Services.Auth || (s.ProjectSocial && snap.Configuration.Network.HTTPSMode == contracts.HTTPSModeCaddy) {
			c.Enabled = false
		}
	}
	return c, nil
}

func (s *Service) saveSocial(ctx context.Context, id string, c social.Config) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	env, err := s.cipher.Encrypt(id, "social:"+c.Provider, data)
	if err != nil {
		return err
	}
	if strings.HasPrefix(id, k3sPrefix) {
		if !s.k3sReady(ctx, id) {
			return errHAUnavailable
		}
		return s.store.SaveK3sSocialLogin(ctx, id, "social:"+c.Provider, env)
	}
	if strings.HasPrefix(id, "ha.") {
		if !s.haSocialReady(ctx, id) {
			return errHAUnavailable
		}
		return s.store.SaveHASocialLogin(ctx, s.SocialHA.ServerID, "social:"+c.Provider, env)
	}
	return s.store.SaveSocialLogin(ctx, id, "social:"+c.Provider, env)
}

func callback(domain string) string { return "https://" + domain + "/auth/v1/callback" }
func (s *Service) socialBase(id, provider, domain string) string {
	if s.ProjectSocial && s.SocialOrigin == "" && contracts.SocialHTTPSOrigin("https://"+domain) {
		return "https://" + domain + social.ProjectPath + provider
	}
	if s.SocialOrigin == "" {
		return ""
	}
	return s.SocialOrigin + "/" + provider + "/" + url.PathEscape(id)
}

func (s *Service) Social(ctx context.Context, id, provider string, input *SocialInput) (SocialStatus, error) {
	var status SocialStatus
	if contracts.SocialProviderName(provider) == "" {
		return status, &Error{404, "UNKNOWN_PROVIDER", "Unknown social provider."}
	}
	if input != nil {
		if !s.socialWrite.TryLock() {
			return status, &Error{409, "SOCIAL_BUSY", "Another provider update is in progress. Retry shortly."}
		}
		defer s.socialWrite.Unlock()
	}
	var domain string
	var legacyCaddy bool
	if strings.HasPrefix(id, k3sPrefix) {
		if !s.k3sReady(ctx, id) {
			return status, errHAUnavailable
		}
		domain = strings.TrimPrefix(s.k3s.binding.API, "https://")
	} else if strings.HasPrefix(id, "ha.") {
		if !s.haSocialReady(ctx, id) {
			return status, errHAUnavailable
		}
		domain = strings.TrimPrefix(s.SocialHA.API, "https://")
	} else {
		var err error
		ctx, _, err = deployment.Resolve(ctx, s.store, s.Nodes, id, "")
		if err != nil {
			return status, err
		}
		snapshot, err := s.store.GetConfiguration(ctx, id)
		if err != nil {
			return status, err
		}
		domain = snapshot.Configuration.General.Domain
		legacyCaddy = s.ProjectSocial && snapshot.Configuration.Network.HTTPSMode == contracts.HTTPSModeCaddy
	}
	old, err := s.SocialConfig(ctx, id, provider)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return status, err
	}
	base := s.socialBase(id, provider, domain)
	if legacyCaddy {
		base = ""
	}
	health := "disabled"
	if base != "" {
		health = "ready"
		if s.SocialReady != nil {
			count := s.SocialReady(ctx)
			if count == 0 {
				health = "unavailable"
			} else if (s.SocialHA != nil || s.k3s != nil && !s.K3sSingleGateway) && count < 2 {
				health = "degraded"
			}
		}
	}
	redirect := callback(domain)
	if input != nil {
		if input.Revision != old.Generation {
			return status, &Error{409, "STALE_PROVIDER", "Reload the latest provider settings before saving."}
		}
		if input.Enabled && (base == "" || domain == "") {
			return status, &Error{400, "MISSING_ORIGIN", "Check the project HTTPS domain and gateway configuration before enabling sign-in."}
		}
		if input.Enabled && health == "unavailable" {
			return status, &Error{503, "GATEWAY_UNAVAILABLE", "The social gateway is offline. Check its container and configuration socket."}
		}
		if old.Registered && old.AppID != input.AppID {
			return status, &Error{409, "IDENTITY_CHANGE", "Changing the AppID requires an identity migration."}
		}
		c := old
		if !input.disableOnly(old) && !c.Apply(provider, input.SocialCredentials) {
			if provider == "alipay" && c.Mode == "certificate" {
				return status, &Error{400, "INVALID_CERTIFICATES", "Check the AppID, matching RSA2 private key, certificate validity and Alipay trust chain."}
			}
			return status, &Error{400, "INVALID_SOCIAL", "Check the application ID and credentials for this provider."}
		}
		c.Generation = rand.Text()
		c.Enabled = input.Enabled
		if base != "" {
			c.Base = base
		}
		c.Redirect = redirect
		if c.Enabled && c.ClientID == "" {
			c.ClientID = rand.Text()
			c.ClientSecret = rand.Text() + rand.Text()
		}
		c.Registered = old.Registered || c.Enabled
		if !c.Registered && old.ClientID == "" {
			if err := s.saveSocial(ctx, id, c); err != nil {
				return status, err
			}
		} else if err := s.syncSocial(ctx, id, old, c); err != nil {
			return status, err
		}
		old = c
	}
	status = SocialStatus{Mode: old.Mode, CertificatesSet: old.Mode == "certificate" && old.PlatformCert != "", Gateway: health, Registered: old.Registered, PublicKeySet: old.PublicKey != "", AppID: old.AppID, SecretSet: old.AppSecret != "", Enabled: old.Enabled, Revision: old.Generation, NeedsSync: old.Registered && (old.Redirect != redirect || old.Base != base)}
	if base != "" {
		status.Callback = base + "/callback"
	}
	if domain != "" {
		status.ProjectURL = "https://" + domain
	}
	// A restored GoTrue database can predate the Manager configuration.
	// Do not advertise a working login URL until the bound writer agrees.
	// Keep the saved revision so an operator can reconcile with an explicit save.
	if input == nil && strings.HasPrefix(id, k3sPrefix) && status.Enabled && !status.NeedsSync {
		status.NeedsSync = !s.CallbackReady(ctx, id, old)
	}
	if status.Enabled && !status.NeedsSync && status.ProjectURL != "" {
		status.LoginURL = status.ProjectURL + "/auth/v1/authorize?provider=custom%3A" + provider
	}
	// Telemetry must never roll back a successful provider change.
	status.Activity, _ = s.socialActivity(ctx, id, provider)
	return status, nil
}

type providerState struct {
	ClientID string `json:"client_id"`
	Enabled  bool   `json:"enabled"`
	Optional bool   `json:"email_optional"`
	TokenURL string `json:"token_url"`
	AuthURL  string `json:"authorization_url"`
	InfoURL  string `json:"userinfo_url"`
}

func (s *Service) syncSocial(ctx context.Context, id string, old, c social.Config) error {
	channelPath := providerPath + "/custom:" + c.Provider
	var remote providerState
	err := s.socialRequest(ctx, id, "GET", channelPath, nil, &remote)
	var admin *Error
	create := errors.As(err, &admin) && admin.Status == 404
	if err != nil && !create {
		return err
	}
	if !create && (old.ClientID == "" || remote.ClientID != old.ClientID) {
		return &Error{409, "PROVIDER_CONFLICT", "This provider is managed elsewhere. It was left unchanged."}
	}
	if !c.Enabled && create {
		return s.saveSocial(ctx, id, c)
	}
	// Reserve credentials before POST. Even a lost response can be reconciled on retry.
	if old.ClientID == "" {
		reserved := old
		reserved.Provider = c.Provider
		reserved.ClientID = c.ClientID
		reserved.ClientSecret = c.ClientSecret
		if err = s.saveSocial(ctx, id, reserved); err != nil {
			return err
		}
	}
	path, method := channelPath, "PUT"
	data := registration(c)
	if create {
		path, method = providerPath, "POST"
		data["identifier"] = "custom:" + c.Provider
		data["provider_type"] = "oauth2"
	}
	if !c.Enabled {
		data = map[string]any{"enabled": false}
	}
	if err = s.socialRequest(ctx, id, method, path, data, nil); err != nil {
		return err
	}
	var actual providerState
	err = s.socialRequest(ctx, id, "GET", channelPath, nil, &actual)
	if err == nil && (actual.ClientID != c.ClientID || actual.Enabled != c.Enabled || c.Enabled && (!actual.Optional || actual.TokenURL != c.Base+"/token" || actual.AuthURL != c.Base+"/authorize" || actual.InfoURL != c.Base+"/userinfo")) {
		err = &Error{502, "SYNC_MISMATCH", "GoTrue did not retain the requested provider settings."}
	}
	if err == nil {
		err = s.saveSocial(ctx, id, c)
	}
	if err == nil {
		return nil
	}
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	rollback := map[string]any{"enabled": false}
	if old.Enabled {
		rollback = registration(old)
	}
	if e := s.socialRequest(recovery, id, "PUT", channelPath, rollback, nil); e != nil {
		return &Error{502, "SYNC_INCOMPLETE", "Provider verification and rollback failed. Retry the save to reconcile GoTrue."}
	}
	return err
}

func registration(c social.Config) map[string]any {
	return map[string]any{
		"name": contracts.SocialProviderName(c.Provider), "enabled": c.Enabled,
		"client_id": c.ClientID, "client_secret": c.ClientSecret, "email_optional": true,
		"authorization_url": c.Base + "/authorize",
		"token_url":         c.Base + "/token",
		"userinfo_url":      c.Base + "/userinfo",
	}
}

// A disabled provider must remain recoverable even after certificate expiry.
// Only unchanged credentials can bypass validation when turning login off.
func (in SocialInput) disableOnly(old social.Config) bool {
	return old.Registered && !in.Enabled && (in.Mode == old.Mode || in.Mode == "") &&
		in.SocialCredentials == (contracts.SocialCredentials{AppID: old.AppID, Mode: in.Mode})
}

// CallbackReady reads through GoTrue's writer route. Never retry registration.
func (s *Service) CallbackReady(ctx context.Context, id string, c social.Config) bool {
	var actual providerState
	return s.socialRequest(ctx, id, "GET", providerPath+"/custom:"+c.Provider, nil, &actual) == nil &&
		actual.Enabled && actual.Optional && actual.ClientID == c.ClientID && actual.TokenURL == c.Base+"/token" && actual.InfoURL == c.Base+"/userinfo" && actual.AuthURL == c.Base+"/authorize"
}
