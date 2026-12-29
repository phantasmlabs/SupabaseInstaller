// Package haedge provides an optional private HTTP upstream for one HA server.
// Control is local to a protected Unix socket; no control routes are public.
package haedge

import (
	"container/list"
	"context"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var invalid = errors.New("HA upstream state unconfirmed")
var serverID = regexp.MustCompile("^[a-f0-9]{32}$")
var layout = regexp.MustCompile("^(AB|AC|BC|ABC)$")

type Edge struct {
	started                  int64
	restLoad, functionLoad   loadMeter
	realtime                 *realtimeMonitor
	dispatch                 dispatchWindow
	writer                   *writerMonitor
	limits                   Limits
	inflight                 int
	waiters                  list.List
	scans                    sync.Mutex
	health                   map[string]healthSample
	mu                       sync.Mutex
	control                  sync.Mutex
	server, seats, dir, held string
	active                   map[string]int
	routes                   map[string]http.Handler
	cache                    map[string]http.Handler
	cachePath                string
	commerce                 bool
	affinity                 bool
	spill                    bool
	probe                    func(context.Context, string) bool
	index                    int
}

func New(dir, server, seats string) (*Edge, error) {
	return NewWithLimits(dir, server, seats, Limits{})
}

func NewWithLimits(dir, server, seats string, limits Limits) (*Edge, error) {
	if !limits.Valid() {
		return nil, invalid
	}
	st, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !st.IsDir() || st.Mode().Perm() != 0700 || !serverID.MatchString(server) || !layout.MatchString(seats) {
		return nil, invalid
	}
	e := &Edge{started: time.Now().UnixNano(), limits: limits, health: map[string]healthSample{}, server: server, seats: seats, dir: dir, active: map[string]int{}, routes: map[string]http.Handler{}}
	raw, err := os.ReadFile(e.marker())
	if err == nil {
		e.held = string(raw)
		if len(e.held) != 1 || !strings.Contains(seats, e.held) {
			return nil, invalid
		}
	} else if !os.IsNotExist(err) {
		return nil, invalid
	}
	for _, r := range seats {
		seat := string(r)
		target := &url.URL{Scheme: "http", Host: "managed-gateway-" + strings.ToLower(seat) + ":8080"}
		e.routes[seat] = &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(target); p.SetXForwarded() }, Transport: &http.Transport{ResponseHeaderTimeout: 45 * time.Second, DisableKeepAlives: true}}
	}
	paths := []string{"/rest/v1/", "/functions/v1/health"}
	if limits.ProbeAuth {
		paths = append(paths, "/auth/v1/health")
	}
	if limits.ProbeStorage {
		paths = append(paths, "/storage/v1/status")
	}
	e.probe = func(ctx context.Context, seat string) bool {
		transport := e.routes[seat].(*httputil.ReverseProxy).Transport
		for _, path := range paths {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://managed-gateway-"+strings.ToLower(seat)+":8080"+path, nil)
			if err != nil {
				return false
			}
			res, err := transport.RoundTrip(req)
			if err != nil {
				return false
			}
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				return false
			}
		}
		return true
	}
	return e, nil
}

func (e *Edge) marker() string { return filepath.Join(e.dir, e.server+".held") }
func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if e.realtime != nil && (r.URL.Path == "/readyz/realtime" || strings.HasPrefix(r.URL.Path, "/realtime/v1/")) {
		e.serveRealtime(w, r)
		return
	}
	ready := r.URL.Path == "/readyz" && (r.Method == http.MethodGet || r.Method == http.MethodHead)
	if !ready && (r.Method == "CONNECT" || (!strings.HasPrefix(r.URL.Path, "/rest/v1/") && !strings.HasPrefix(r.URL.Path, "/functions/v1/") && !strings.HasPrefix(r.URL.Path, "/auth/v1/") && !strings.HasPrefix(r.URL.Path, "/storage/v1/"))) {
		http.NotFound(w, r)
		return
	}
	if meter := e.serviceMeter(r.URL.Path); meter != nil {
		tracked := &meteredResponse{ResponseWriter: w}
		meter.active.Add(1)
		defer tracked.finish(meter)
		w = tracked
	}
	// Bind both queue time and upstream work to one uninterrupted writer.
	var permit context.Context
	if e.writer != nil {
		e.mu.Lock()
		if e.writerReady(time.Now()) {
			permit = e.writer.permit
		}
		e.mu.Unlock()
		if permit == nil {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(permit, cancel)
		defer func() { stop(); cancel() }()
		r = r.WithContext(ctx)
	}
	seat, status := e.admitRanked(r.Context(), ready, e.readRanking(r))
	if permit != nil && permit.Err() != nil {
		if !ready && seat != "" {
			e.finish(seat)
		}
		seat, status = "", http.StatusServiceUnavailable
	}
	// Charge after the queue and writer checks, just before dispatch, so
	// draining a backlog cannot produce a burst above the project rate.
	if !ready && seat != "" && e.limits.MaxRPS > 0 {
		e.mu.Lock()
		allowed := e.dispatch.allow(time.Now(), e.limits.MaxRPS)
		e.mu.Unlock()
		if !allowed {
			e.finish(seat)
			seat, status = "", http.StatusTooManyRequests
		}
	}
	if status == 0 {
		return
	}
	if ready || seat == "" {
		w.Header().Set("Cache-Control", "no-store")
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(status)
		return
	}
	defer e.finish(seat)
	if e.mayCache(r) {
		e.cache[seat].ServeHTTP(w, r)
		return
	}
	e.routes[seat].ServeHTTP(w, r)
}

// Persist isolation before acknowledging it. Never reopen on a timeout.
func (e *Edge) change(ctx context.Context, action, seat string) error {
	if len(seat) != 1 || !strings.Contains(e.seats, seat) {
		return invalid
	}
	// Probe from the actual upstream network before removing a route,
	// and again before returning a replacement to the pool.
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	e.refresh(probeCtx)
	if action == "release" {
		e.mu.Lock()
		confirming := e.health[seat].successes == 1
		e.mu.Unlock()
		if confirming {
			select {
			case <-probeCtx.Done():
				return invalid
			case <-time.After(250 * time.Millisecond):
			}
			e.refresh(probeCtx)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if probeCtx.Err() != nil {
		return invalid
	}
	for _, r := range e.seats {
		member := string(r)
		if ((action == "hold" && member != seat) || (action == "release" && member == seat)) && !e.healthy(member, time.Now()) {
			return invalid
		}
	}
	if e.held != "" && e.held != seat {
		return invalid
	}
	dir, err := os.Open(e.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	switch action {
	case "hold":
		if e.held == "" {
			f, err := os.OpenFile(e.marker(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			_, err = f.WriteString(seat)
			if err == nil {
				err = f.Sync()
			}
			closeErr := f.Close()
			if err != nil || closeErr != nil || dir.Sync() != nil {
				return invalid
			}
			e.held = seat
			e.wake()
		}
		for e.active[seat] != 0 {
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				e.mu.Lock()
				return ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
			e.mu.Lock()
		}
		for _, r := range e.seats {
			if member := string(r); member != seat && !e.healthy(member, time.Now()) {
				return invalid
			}
		}
		return ctx.Err()
	case "release":
		if e.held != seat || e.active[seat] != 0 || os.Remove(e.marker()) != nil || dir.Sync() != nil {
			return invalid
		}
		e.held = ""
		e.wake()
		return nil
	}
	return invalid
}
