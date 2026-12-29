package haedge

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const realtimeHost = "realtime-dev.supabase-realtime"

// Realtime follows the writer, including when it is not an application
// gateway seat. App-only drains do not tear down these subscriptions.
type realtimeMonitor struct {
	key       string
	transport http.RoundTripper
	sample    healthSample
	session   context.Context
	cancel    context.CancelFunc
	active    map[string]int
}

// ConfigureRealtime runs before StartHealth. Only an anonymous project token
// may be used for tenant probes. The tenant verifies its signature.
func (e *Edge) ConfigureRealtime(key string) error {
	if key == "" {
		return nil
	}
	if e.writer == nil || e.realtime != nil || len(key) > 4096 {
		return invalid
	}
	parts := strings.Split(key, ".")
	if len(parts) != 3 {
		return invalid
	}
	var claims struct {
		Role string `json:"role"`
	}
	for i, part := range parts {
		b, err := base64.RawURLEncoding.Strict().DecodeString(part)
		if err != nil || len(b) == 0 || base64.RawURLEncoding.EncodeToString(b) != part {
			return invalid
		}
		if i == 1 && (json.Unmarshal(b, &claims) != nil || claims.Role != "anon") {
			return invalid
		}
	}
	e.realtime = &realtimeMonitor{key: key, active: map[string]int{}, transport: &http.Transport{
		DisableKeepAlives: true, ResponseHeaderTimeout: 10 * time.Second,
	}}
	return nil
}

func realtimeURL(seat string) *url.URL {
	return &url.URL{Scheme: "http", Host: "managed-realtime-" + strings.ToLower(seat) + ":4000"}
}

func (e *Edge) refreshRealtime(ctx context.Context) {
	e.mu.Lock()
	if !e.writerReady(time.Now()) {
		e.mu.Unlock()
		return
	}
	permit, seat := e.writer.permit, e.writer.current.seat
	e.mu.Unlock()
	m := e.realtime
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, realtimeURL(seat).String()+"/api/tenants/realtime-dev/health", nil)
	req.Host = realtimeHost
	req.Header.Set("Authorization", "Bearer "+m.key)
	res, err := m.transport.RoundTrip(req)
	ok := err == nil && res.StatusCode == http.StatusOK
	if res != nil {
		res.Body.Close()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if permit != e.writer.permit || !e.writerReady(now) {
		return
	}
	s := m.sample
	m.sample = healthSample{permit: permit, checked: now}
	if s.permit != permit || now.Sub(s.checked) >= healthLifetime || !ok || ctx.Err() != nil {
		if m.cancel != nil {
			m.cancel()
		}
		m.session, m.cancel = nil, nil
		s.successes = 0
	}
	if !ok || ctx.Err() != nil {
		return
	}
	m.sample.successes = min(2, s.successes+1)
	if m.sample.successes == 2 && m.session == nil {
		m.session, m.cancel = context.WithCancel(permit)
	}
}

// The shared cap also counts long-lived WebSockets. A saturated upgrade
// returns immediately so waiting subscriptions cannot starve API requests.
func (e *Edge) admitRealtime(ready bool) (string, context.Context, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.realtime
	now := time.Now()
	if !e.writerReady(now) || m.session == nil || m.session.Err() != nil || m.sample.permit != e.writer.permit || now.Sub(m.sample.checked) >= healthLifetime {
		return "", nil, http.StatusServiceUnavailable
	}
	seat := e.writer.current.seat
	if ready {
		return "", nil, http.StatusOK
	}
	if e.waiters.Len() > 0 || e.limits.MaxInflight > 0 && e.inflight >= e.limits.MaxInflight ||
		e.seatFull(seat) || !e.dispatch.allow(now, e.limits.MaxRPS) {
		return "", nil, http.StatusTooManyRequests
	}
	m.active[seat]++
	e.inflight++
	return seat, m.session, http.StatusOK
}

func (e *Edge) seatFull(seat string) bool {
	active := e.active[seat]
	if e.realtime != nil {
		active += e.realtime.active[seat]
	}
	return e.limits.MaxPerSeat > 0 && active >= e.limits.MaxPerSeat
}

func (e *Edge) serveRealtime(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ready := r.URL.Path == "/readyz/realtime" && (r.Method == http.MethodGet || r.Method == http.MethodHead)
	path := ""
	switch {
	case ready:
	case r.Method == http.MethodGet && r.URL.Path == "/realtime/v1/websocket" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		path = "/socket/websocket"
	case r.Method == http.MethodPost && r.URL.Path == "/realtime/v1/api/broadcast" && r.Header.Get("Upgrade") == "":
		path = "/api/broadcast"
	default:
		http.NotFound(w, r)
		return
	}
	if !ready {
		q, err := url.ParseQuery(r.URL.RawQuery)
		keys := append(q["apikey"], r.Header.Values("apikey")...)
		if err != nil || len(keys) == 0 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		for _, v := range keys {
			if subtle.ConstantTimeCompare([]byte(v), []byte(e.realtime.key)) != 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
	}
	seat, session, status := e.admitRealtime(ready)
	if ready || status != http.StatusOK {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(status)
		return
	}
	defer func() {
		e.mu.Lock()
		e.realtime.active[seat]--
		e.inflight--
		e.wake()
		e.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(session, cancel)
	defer func() { stop(); cancel() }()
	if session.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	proxy := httputil.ReverseProxy{
		Transport: e.realtime.transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(realtimeURL(seat))
			p.Out.URL.Path, p.Out.URL.RawPath = path, ""
			p.Out.Host = realtimeHost
			p.SetXForwarded()
			p.Out.Header.Set("X-Forwarded-Host", realtimeHost)
			p.Out.Header.Set("X-Forwarded-Prefix", "/realtime/v1/")
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusServiceUnavailable) },
	}
	if path == "/socket/websocket" {
		w = &realtimeTunnel{ResponseWriter: w, ctx: ctx}
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// ReverseProxy cancels the backend on revocation. Close the hijacked
// downstream socket too so even a stalled client cannot keep a seat busy.
type realtimeTunnel struct {
	http.ResponseWriter
	ctx context.Context
}

func (w *realtimeTunnel) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		context.AfterFunc(w.ctx, func() { conn.Close() })
	}
	return conn, rw, err
}
