// Package social bridges social login to GoTrue custom OAuth2.
package social

import (
	"context"

	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"time"

	"supabase-manager/internal/contracts"
)

const ProjectPath = "/oauth/v1/"
const DomainKey = "domain:"

type Config struct {
	// Resolved by Manager for project-domain requests, never taken from a query parameter.
	ProjectID                             string `json:",omitempty"`
	Mode, AppCert, PlatformCert, RootCert string
	Provider                              string
	AppID, AppSecret, PublicKey           string
	ClientID, ClientSecret                string
	Redirect, Base, Generation            string
	Enabled, Registered                   bool
}

type Lookup func(context.Context, string, string) (Config, error)

type Gateway struct {
	record   func(AuditEvent)
	lookup   Lookup
	client   *http.Client
	grants   Grants
	waitAuth func(context.Context, string, Config) bool
	pending  chan struct{}
}

func New(lookup Lookup, grants Grants) *Gateway {
	return &Gateway{lookup: lookup, grants: grants, client: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	for _, action := range []string{"GET /authorize", "GET /callback", "POST /token", "GET /userinfo"} {
		method, path, _ := strings.Cut(action, " ")
		handle := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if r.Method != method || len(r.URL.RawQuery) > 16384 {
				w.WriteHeader(400)
				return
			}
			provider := r.PathValue("provider")
			if contracts.SocialProviderName(provider) == "" {
				w.WriteHeader(404)
				return
			}
			event := &eventWriter{ResponseWriter: w, status: 200}
			defer event.finish(provider, path, time.Now())
			w = event
			key := r.PathValue("id")
			project := key == ""
			if project {
				if !contracts.SocialHTTPSOrigin("https://"+r.Host) || r.URL.EscapedPath() != ProjectPath+provider+path {
					w.WriteHeader(404)
					return
				}
				key = DomainKey + r.Host
			} else if strings.HasPrefix(key, DomainKey) {
				w.WriteHeader(404)
				return
			}
			cfg, err := g.lookup(r.Context(), key, provider)
			if project {
				if cfg.ProjectID == "" || cfg.Base != "https://"+r.Host+ProjectPath+provider {
					w.WriteHeader(404)
					return
				}
				r.SetPathValue("id", cfg.ProjectID)
			}
			if err != nil || !cfg.Enabled || cfg.Provider != provider || cfg.Generation == "" {
				w.WriteHeader(404)
				return
			}
			event.project, event.record = r.PathValue("id"), g.record
			g.handle(w, r, cfg, path)
		}
		mux.HandleFunc(method+" /{provider}/{id}"+path, handle)
		mux.HandleFunc(method+" "+ProjectPath+"{provider}"+path, handle)
	}
	return mux
}

func respond(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (g *Gateway) handle(w http.ResponseWriter, r *http.Request, c Config, path string) {
	q := r.URL.Query()
	scope := func(stage string) string { return grantScope(r.PathValue("id"), c, stage) }
	switch path {
	case "/authorize":
		state := q.Get("state")
		if state == "" || len(state) > 8192 || q.Get("client_id") != c.ClientID || q.Get("redirect_uri") != c.Redirect || q.Get("response_type") != "code" {
			w.WriteHeader(400)
			return
		}
		nonce, err := g.grants.Issue(r.Context(), scope("/callback"), state, 5*time.Minute)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		if nonce == "" {
			w.WriteHeader(429)
			return
		}
		http.Redirect(w, r, c.authorize(nonce), 302)
	case "/callback":
		state, err := g.grants.Take(r.Context(), scope(path), q.Get("state"))
		if err != nil {
			w.WriteHeader(503)
			return
		}
		if state == "" {
			w.WriteHeader(400)
			return
		}
		out := url.Values{"state": {state}}
		code := q.Get("code")
		if c.Provider == "alipay" {
			code = q.Get("auth_code")
		}
		if code == "" || q.Get("error") != "" {
			out.Set("error", "access_denied")
		} else if subject := g.exchange(r.Context(), c, code); subject != "" {
			if id := r.PathValue("id"); strings.HasPrefix(id, "ha.") {
				if g.waitAuth == nil {
					http.Error(w, "Sign-in unavailable. Return to the application and start a new login.", http.StatusServiceUnavailable)
					return
				}
				select {
				case g.pending <- struct{}{}:
					defer func() { <-g.pending }()
				default:
					http.Error(w, "Sign-in unavailable. Return to the application and start a new login.", http.StatusServiceUnavailable)
					return
				}
				if !g.waitAuth(r.Context(), id, c) {
					http.Error(w, "Sign-in unavailable. Return to the application and start a new login.", http.StatusServiceUnavailable)
					return
				}
			}
			ticket, err := g.grants.Issue(r.Context(), scope("/token"), subject, time.Minute)
			if err != nil || ticket == "" {
				out.Set("error", "temporarily_unavailable")
			} else {
				out.Set("code", ticket)
			}
		} else {
			out.Set("error", "server_error")
		}
		http.Redirect(w, r, c.Redirect+"?"+out.Encode(), 302)
	case "/token":
		r.Body = http.MaxBytesReader(w, r.Body, 16384)
		if r.ParseForm() != nil {
			w.WriteHeader(400)
			return
		}
		f := r.PostForm
		id, secret, ok := r.BasicAuth()
		if !ok {
			id, secret = f.Get("client_id"), f.Get("client_secret")
		}
		if id != c.ClientID || subtle.ConstantTimeCompare([]byte(secret), []byte(c.ClientSecret)) != 1 {
			respond(w, 401, map[string]string{"error": "invalid_client"})
			return
		}
		if f.Get("grant_type") != "authorization_code" || f.Get("redirect_uri") != c.Redirect {
			respond(w, 400, map[string]string{"error": "invalid_request"})
			return
		}
		sub, err := g.grants.Take(r.Context(), scope(path), f.Get("code"))
		if err != nil {
			w.WriteHeader(503)
			return
		}
		if sub == "" {
			respond(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		token, err := g.grants.Issue(r.Context(), scope("/userinfo"), sub, time.Minute)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		if token == "" {
			w.WriteHeader(429)
			return
		}
		respond(w, 200, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": 60})
	case "/userinfo":
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.WriteHeader(401)
			return
		}
		sub, err := g.grants.Take(r.Context(), scope(path), bearer)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		if sub == "" {
			w.WriteHeader(401)
			return
		}
		respond(w, 200, map[string]string{"sub": sub, "id": sub})
	}
}

func (g *Gateway) wechat(ctx context.Context, c Config, code string) string {
	values := url.Values{"appid": {c.AppID}, "secret": {c.AppSecret}, "code": {code}, "grant_type": {"authorization_code"}}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.weixin.qq.com/sns/oauth2/access_token?"+values.Encode(), nil)
	if err != nil {
		return ""
	}
	res, err := g.client.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var info struct {
		OpenID      string `json:"openid"`
		AccessToken string `json:"access_token"`
		ErrCode     int    `json:"errcode"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&info) != nil || info.ErrCode != 0 || info.OpenID == "" || info.AccessToken == "" {
		return ""
	}
	return c.AppID + ":" + info.OpenID
}
