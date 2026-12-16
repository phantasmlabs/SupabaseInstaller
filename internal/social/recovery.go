package social

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// Only the read-only provider probe is retried. Never repeat the external
// exchange or mint a one-minute code while Auth has no route to a writer.
func CallbackHandler(base http.Handler, lookup Lookup, probe func(context.Context, string, Config) bool) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", base)
	mux.HandleFunc("GET /callback-ready/{provider}/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, p := r.PathValue("id"), r.PathValue("provider")
		w.Header().Set("Cache-Control", "no-store")
		if !validID(id) || !strings.HasPrefix(id, "ha.") || contracts.SocialProviderName(p) == "" {
			w.WriteHeader(400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2500*time.Millisecond)
		defer cancel()
		c, err := lookup(ctx, id, p)
		if err != nil || !c.Enabled || c.Provider != p || c.Generation == "" || grantScope(id, c, "/callback") != r.Header.Get("X-Callback-Scope") {
			w.WriteHeader(409)
			return
		}
		if !probe(ctx, id, c) {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	return mux
}

func (b *Bridge) waitAuth(ctx context.Context, id string, c Config) bool {
	return b.waitForProbes(ctx, id, c, 1500*time.Millisecond)
}

func (b *Bridge) waitForProbes(ctx context.Context, id string, c Config, interval time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, 85*time.Second)
	defer cancel()
	// A healthy first probe has no delay. After a failed read, require
	// consecutive successes before handing a one-use code to the browser.
	previousReady := true
	for {
		req, err := http.NewRequestWithContext(ctx, "GET", "http://manager/callback-ready/"+c.Provider+"/"+url.PathEscape(id), nil)
		if err != nil {
			return false
		}
		req.Header.Set("X-Callback-Scope", grantScope(id, c, "/callback"))
		res, err := b.client.Do(req)
		ready := false
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 204 {
				if previousReady {
					return true
				}
				ready = true
			} else if res.StatusCode < 500 {
				return false
			}
		}
		previousReady = ready
		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}
