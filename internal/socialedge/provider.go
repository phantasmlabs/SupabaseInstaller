package socialedge

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"supabase-manager/internal/contracts"
)

// Re-encode only Manager's registration fields. Never forward arbitrary provider
// settings, alternate endpoints or a second JSON object to Auth.
func registration(r *http.Request, login, server string) bool {
	var p struct {
		Identifier    string `json:"identifier,omitempty"`
		Type          string `json:"provider_type,omitempty"`
		Name          string `json:"name,omitempty"`
		Client        string `json:"client_id,omitempty"`
		Secret        string `json:"client_secret,omitempty"`
		Authorization string `json:"authorization_url,omitempty"`
		Token         string `json:"token_url,omitempty"`
		Info          string `json:"userinfo_url,omitempty"`
		Email         bool   `json:"email_optional,omitempty"`
		Enabled       *bool  `json:"enabled"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF || p.Enabled == nil {
		return false
	}
	var id string
	if r.Method == http.MethodPost {
		if !strings.HasPrefix(p.Identifier, "custom:") || p.Type != "oauth2" || !*p.Enabled {
			return false
		}
		id = strings.TrimPrefix(p.Identifier, "custom:")
	} else {
		if p.Identifier != "" || p.Type != "" {
			return false
		}
		_, id, _ = strings.Cut(r.URL.Path, "/custom:")
	}
	base := login + "/" + id + "/ha." + server
	if contracts.SocialProviderName(id) == "" {
		return false
	}
	if *p.Enabled {
		if p.Authorization != base+"/authorize" || p.Token != base+"/token" || p.Info != base+"/userinfo" || p.Client == "" || p.Secret == "" || !p.Email {
			return false
		}
	} else if p.Name != "" || p.Client != "" || p.Secret != "" || p.Authorization != "" || p.Token != "" || p.Info != "" || p.Email {
		return false
	}
	body, err := json.Marshal(p)
	if err != nil {
		return false
	}
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.Header.Set("Content-Type", "application/json")
	return true
}
