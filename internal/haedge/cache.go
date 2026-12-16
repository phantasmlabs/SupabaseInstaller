package haedge

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var cacheRelation = regexp.MustCompile(`^[a-z_][a-z_0-9]{0,62}$`)

type cacheOriginal struct{}

// ConfigureReadCache is called once before starting the listener. The cache
// is private to a seat, never a new route around admission or writer checks.
func (e *Edge) ConfigureReadCache(relation string) error {
	if e.cache != nil {
		return invalid
	}
	if relation == "" {
		return nil
	}
	if !cacheRelation.MatchString(relation) {
		return invalid
	}
	e.cachePath = "/rest/v1/" + relation
	e.cache = make(map[string]http.Handler, len(e.seats))
	for _, s := range e.seats {
		seat := string(s)
		target := &url.URL{Scheme: "http", Host: "read-cache-" + strings.ToLower(seat) + ":8081"}
		e.cache[seat] = &httputil.ReverseProxy{
			// Do not add forwarding headers. Authorization and the remaining
			// request headers are checked again by the cache on every request.
			Rewrite: func(p *httputil.ProxyRequest) {
				p.SetURL(target)
				// Retain the original Host and TLS details for the direct path.
				p.Out = p.Out.WithContext(context.WithValue(p.Out.Context(), cacheOriginal{}, p.In))
			},
			Transport: &http.Transport{
				DialContext:        (&net.Dialer{Timeout: time.Second}).DialContext,
				DisableCompression: true, MaxIdleConnsPerHost: 128, IdleConnTimeout: 15 * time.Second,
				ResponseHeaderTimeout: 45 * time.Second,
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				// A failed dial cannot have dispatched this request. Preserve the
				// same permit, seat and request charge. Never repeat an HTTP
				// response, timeout after dispatch or canceled request.
				var op *net.OpError
				original, ok := r.Context().Value(cacheOriginal{}).(*http.Request)
				if ok && original.Method == http.MethodGet && r.Context().Err() == nil && errors.As(err, &op) && op.Op == "dial" {
					e.routes[seat].ServeHTTP(w, original)
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusBadGateway)
			},
		}
	}
	return nil
}

// EnableCommerce routes only the explicitly installed commerce endpoints.
// The buy RPC is never cached or retried after dispatch.
func (e *Edge) EnableCommerce() error {
	if e.cachePath != "/rest/v1/sbi_products" {
		return invalid
	}
	e.commerce = true
	return nil
}

// Reject extra headers before ReverseProxy can strip hop-by-hop fields or
// normalize a malformed query into a cacheable request.
func (e *Edge) mayCache(r *http.Request) bool {
	if e.commerce && r.Method == http.MethodPost && r.URL.Path == "/rest/v1/rpc/sbi_buy" && r.URL.RawPath == "" && r.URL.RawQuery == "" {
		return true
	}
	order := e.commerce && r.URL.Path == "/rest/v1/sbi_orders" && r.URL.RawQuery == "order=placed_at.desc&limit=10"
	if e.cache == nil || r.Method != http.MethodGet || (!order && r.URL.Path != e.cachePath) || r.URL.RawPath != "" ||
		r.ContentLength != 0 || (r.Body != nil && r.Body != http.NoBody) || len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 ||
		strings.ContainsAny(r.URL.RawQuery, "%+;") || r.Header.Get("X-SBI-Read-Consistency") != "eventual" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return false
	}
	for name, values := range r.Header {
		if len(values) != 1 {
			return false
		}
		switch name {
		case "Authorization", "X-Sbi-Read-Consistency", "User-Agent", "Accept", "Accept-Encoding", "Content-Type":
		default:
			return false
		}
	}
	return true
}
