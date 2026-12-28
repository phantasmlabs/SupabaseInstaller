package social

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

const SocketPath = "/run/social/config.sock"

// The private volume carries config reads and one-time exchanges. Never mount
// this socket on the public HTTP mux or expose the Manager API to the gateway.
func ConfigHandler(lookup Lookup, grants Grants) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /grants/{action}", grantHandler(grants))
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		if !grants.Ready(r.Context()) {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /config/{provider}/{id}", func(w http.ResponseWriter, r *http.Request) {
		provider, id := r.PathValue("provider"), r.PathValue("id")
		w.Header().Set("Cache-Control", "no-store")
		if contracts.SocialProviderName(provider) == "" || !validID(id) {
			w.WriteHeader(404)
			return
		}
		cfg, err := lookup(r.Context(), id, provider)
		if err != nil || !cfg.Enabled || cfg.Provider != provider || cfg.Generation == "" {
			w.WriteHeader(404)
			return
		}
		respond(w, 200, cfg)
	})
	return mux
}

func validID(id string) bool {
	return id != "" && id != "." && id != ".." && (len(id) <= 128 || strings.HasPrefix(id, DomainKey) && len(id) <= len(DomainKey)+253) && !strings.ContainsAny(id, "/\\")
}

func Listen(path string) (net.Listener, error) {
	fi, err := os.Lstat(path)
	if err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("config socket path occupied")
		}
		if conn, e := net.DialTimeout("unix", path, time.Second); e == nil {
			conn.Close()
			return nil, errors.New("config socket already active")
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

type Bridge struct {
	origin string
	client *http.Client
}

func newBridge(origin string, transport *http.Transport) *Bridge {
	transport.IdleConnTimeout = 30 * time.Second
	transport.MaxConnsPerHost = 32
	return &Bridge{origin: origin, client: &http.Client{Timeout: 3 * time.Second, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func NewBridge(path string) *Bridge {
	return newBridge("http://manager", &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	})
}

func (b *Bridge) Lookup(ctx context.Context, id, provider string) (Config, error) {
	var c Config
	if !validID(id) || contracts.SocialProviderName(provider) == "" {
		return c, errors.New("invalid provider request")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", b.origin+"/config/"+provider+"/"+url.PathEscape(id), nil)
	if err != nil {
		return c, err
	}
	res, err := b.client.Do(req)
	if err != nil {
		return c, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return c, errors.New("provider unavailable")
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 256<<10)).Decode(&c)
	return c, err
}

func (b *Bridge) Handler() http.Handler {
	mux := http.NewServeMux()
	g := New(b.Lookup, b)
	g.record = b.record
	g.waitAuth = b.waitAuth
	g.pending = make(chan struct{}, 128)
	mux.Handle("/", g.Handler())
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		if !b.Ready(r.Context()) {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	return mux
}

func Ready(ctx context.Context, client *http.Client, endpoint string) bool {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return false
	}
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 204
}
