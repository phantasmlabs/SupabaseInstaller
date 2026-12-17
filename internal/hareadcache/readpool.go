package hareadcache

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// readController adjusts actual permits in the existing FIFO. Counters and
// limits are protected by lane.mu. This does not resize PostgreSQL max_connections.
type readController struct {
	adaptive           bool
	floor, start       int
	healthy, congested int
	severe             int
}

// Sample headers, not time spent in our own queue. Demand grows concurrency
// only when the backend has spare latency budget. Ignore isolated errors;
// repeated pressure cuts at most one eighth each window, never to zero.
func (d *readController) adjust(g *lane, now time.Time, elapsed time.Duration, overloaded bool) {
	g.samples++
	if overloaded {
		g.Overloads++
		g.busy++
	}
	if elapsed >= 75*time.Millisecond {
		g.slow++
	}
	if g.nextSample.IsZero() {
		g.nextSample = now.Add(2 * sampleWindow)
	}
	if now.Before(g.nextSample) {
		return
	}
	if d.adaptive {
		// Bound new queue admissions during hard outages. Existing waiters
		// keep their FIFO position. Reopen on a healthy window before
		// increasing permits to avoid a flood of probes.
		if g.busy >= 4 && g.busy*2 >= g.samples {
			// A WAL catch-up burst can saturate a single window. Reduce
			// permits immediately but only shed queued arrivals if sustained.
			d.severe++
			g.shedding = d.severe >= 2
		} else {
			d.severe = 0
			if g.busy == 0 && g.slow*10 < g.samples {
				g.shedding = false
			}
		}
	}
	switch {
	case g.busy >= 2 && g.busy*20 >= g.samples || g.samples >= 8 && g.slow*4 >= g.samples:
		d.healthy = 0
		d.congested++
		if d.congested >= 2 || g.busy >= 4 && g.busy*2 >= g.samples {
			step := max(1, g.Limit/8)
			if g.shedding || d.severe > 0 {
				step = max(1, g.Limit/2)
			}
			g.Limit = max(d.floor, g.Limit-step)
		}
	case g.busy == 0 && g.slow*10 < g.samples:
		d.congested = 0
		d.healthy++
		if d.healthy >= 2 {
			switch {
			case g.Waiting > 0:
				step := 2
				if d.adaptive {
					step = max(step, g.Limit/4)
				}
				g.Limit = min(g.max, g.Limit+min(step, g.Waiting))
			case g.Limit < d.start:
				g.Limit++
			case g.Limit > d.start && g.Active < g.Limit/2:
				g.Limit--
			}
		}
	default:
		d.healthy, d.congested = 0, 0
	}
	g.busy, g.slow, g.samples = 0, 0, 0
	g.nextSample = now.Add(2 * sampleWindow)
}

// ReadPool schedules only cacheable, eventual reads after admission. The
// original limiter wraps this transport, retaining the permit until body close.
// Direct fallbacks and writes retain their original transport and seat.
type ReadPool struct {
	mu          sync.Mutex
	next        http.RoundTripper
	home        string
	gateways    []readGateway
	cursor      int
	unavailable uint64
}

type readGateway struct {
	host            string
	active          int
	latency         time.Duration
	calls, failures uint64
	streak          int
	epoch           uint64
	probe           bool
	until           time.Time
}

type GatewayStats struct {
	Gateway  string `json:"gateway"`
	Active   int    `json:"awaiting_headers"`
	Latency  int64  `json:"ewma_us"`
	Calls    uint64 `json:"calls"`
	Failures uint64 `json:"failures"`
	Cooling  bool   `json:"cooling"`
}

func (p *ReadPool) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]GatewayStats, len(p.gateways))
	for i, g := range p.gateways {
		out[i] = GatewayStats{g.host, g.active, g.latency.Microseconds(), g.calls, g.failures, !g.until.IsZero()}
	}
	return map[string]any{"gateways": out, "unavailable": p.unavailable}
}

// EnableReadPool must be called after EnableCommerce, before serving.
// Managed routing permissions are per seat, including HA Edge holds and
// capacity reservations. Never forward to a different managed gateway.
// Only the isolated benchmark's fixed gw0..2 aliases support cross-routing.
func (c *Proxy) EnableReadPool(origins string) error {
	invalid := errors.New("read pool requires local commerce gateway or isolated lab gateway set")
	tr, ok := c.transport.(*limitedTransport)
	if !ok || c.limits == nil || c.limits.read == nil || tr.Limits != c.limits || c.pool != nil || c.origin == nil || c.origin.Scheme != "http" {
		return invalid
	}
	p := &ReadPool{next: tr.next, home: c.origin.Host}
	seen := map[string]bool{}
	for raw := range strings.SplitSeq(origins, ",") {
		host := strings.TrimPrefix(raw, "http://")
		if raw == "http://" || raw == host || seen[host] {
			return invalid
		}
		if origins != c.origin.String() && host != "gw0:8080" && host != "gw1:8080" && host != "gw2:8080" {
			return invalid
		}
		seen[host] = true
		p.gateways = append(p.gateways, readGateway{host: host})
	}
	if !seen[p.home] {
		return invalid
	}
	g := c.limits.read
	g.Limit = min(g.max, 24)
	g.capacity = 640
	g.dynamic = &readController{floor: max(1, g.Limit*2/3), start: g.Limit}
	if c.p6 {
		g.dynamic.adaptive = true
		g.dynamic.floor = max(1, g.Limit/3)
	}
	c.pool = p
	c.transport = &limitedTransport{c.limits, p}
	return nil
}

// A cooling gateway receives a single trial after its deadline. Older in-flight
// responses cannot cancel a newer cooldown. Healthy seats are weighted by
// observed header latency and outstanding requests, with a rotating tie break.
func (p *ReadPool) choose(now time.Time) (*readGateway, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	best := -1
	var score time.Duration
	for i := range len(p.gateways) {
		idx := (p.cursor + i) % len(p.gateways)
		g := &p.gateways[idx]
		if g.probe || now.Before(g.until) {
			continue
		}
		if !g.until.IsZero() {
			g.probe = true
			best = idx
			break
		}
		cost := time.Duration(g.active+1) * min(80*time.Millisecond, max(5*time.Millisecond, g.latency))
		if best < 0 || cost < score {
			best, score = idx, cost
		}
	}
	if best < 0 {
		p.unavailable++
		return nil, 0
	}
	g := &p.gateways[best]
	p.cursor = (best + 1) % len(p.gateways)
	g.calls++
	g.active++
	return g, g.epoch
}

func (p *ReadPool) complete(g *readGateway, epoch uint64, now time.Time, elapsed time.Duration, canceled, failed, offline bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g.active--
	if failed && !canceled {
		g.failures++
	}
	if g.epoch != epoch {
		return
	}
	g.probe = false
	if canceled {
		return
	}
	if failed {
		g.streak++
		// A single replica guard rejection need not remove a gateway.
		if len(p.gateways) > 1 && (offline || g.streak >= 3 || !g.until.IsZero()) {
			g.epoch++
			g.until = now.Add(250 * time.Millisecond)
		}
		return
	}
	if g.latency == 0 || !g.until.IsZero() {
		g.latency = elapsed
	} else {
		g.latency += (elapsed - g.latency) / 8
	}
	g.streak = 0
	g.until = time.Time{}
}

func (p *ReadPool) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || r.URL.Host != p.home || r.Header.Get("X-SBI-Read-Consistency") != "eventual" {
		return p.next.RoundTrip(r)
	}
	start := time.Now()
	g, epoch := p.choose(start)
	if g == nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Header: http.Header{"Cache-Control": {"no-store"}, "Retry-After": {"1"}}, Body: http.NoBody, Request: r}, nil
	}
	// Empty GET body. The underlying transport owns request-body closure.
	out := r.WithContext(r.Context())
	u := *r.URL
	u.Host = g.host
	out.URL = &u
	out.Host = g.host
	res, err := p.next.RoundTrip(out)
	now := time.Now()
	offline := err != nil || res.StatusCode == 502 || res.StatusCode == 504
	p.complete(g, epoch, now, now.Sub(start), r.Context().Err() != nil, offline || res.StatusCode == 503 || res.StatusCode == 429, offline)
	return res, err
}
