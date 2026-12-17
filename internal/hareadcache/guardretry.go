package hareadcache

import (
	"bytes"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"time"
)

// Only retry policy-validated, bodyless eventual catalog reads. Keep the
// singleflight reservation but release the origin permit during backoff.
// A shard can use its own writer for the last attempt, never another shard.
func (c *Proxy) catalogFetch(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		out := req
		if !c.p6 || attempt > 0 {
			out = req.Clone(req.Context())
		}
		res, err := c.transport.RoundTrip(out)
		if err != nil || c.pool == nil || req.Method != http.MethodGet || attempt >= 2 || res.StatusCode != 503 || res.ContentLength < 0 || res.ContentLength > 1024 {
			return res, err
		}
		// PostgREST may explicitly permit immediate retry. Only a single
		// zero is unambiguous. Respect positive, dated or conflicting hints.
		hints := res.Header.Values("Retry-After")
		if len(hints) != 0 && !(c.p6 && len(hints) == 1 && hints[0] == "0") {
			return res, nil
		}
		primary := c.p6 && c.ShardPrimary != nil && c.policy.mayRead(req, c.policy.Relation)
		if res.ContentLength == 0 && !primary {
			return res, nil
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 1025))
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		res.Body = io.NopCloser(bytes.NewReader(body))
		var failure struct{ Code, Message string }
		// An empty 503 without backoff may indicate a gateway with no
		// available replicas. Never retry it on the same replica route.
		empty := primary && len(body) == 0 && res.ContentLength == 0
		if !empty && (json.Unmarshal(body, &failure) != nil || failure.Code != "PT503" || failure.Message != "Replica read unavailable") {
			return res, nil
		}
		fallback := primary && (empty || attempt == 1)
		if !fallback {
			delay := time.Duration(25+50*attempt) * time.Millisecond
			if c.p6 {
				// Give replay time to progress while avoiding a burst of
				// simultaneous retries against cooling gateways.
				delay = max(2*delay, c.pool.cooldown(time.Now())) + rand.N(15*time.Millisecond)
			}
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(delay):
			}
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		ready := c.ready
		c.mu.Unlock()
		if !ready {
			return res, nil
		}
		c.guardRetries.Add(1)
		if fallback {
			// Direct PostgREST still validates the original JWT. A new
			// read permit is required; never bypass local admission.
			out := req.Clone(req.Context())
			out.URL.Scheme, out.URL.Host = c.ShardPrimary.Scheme, c.ShardPrimary.Host
			out.Host = c.ShardPrimary.Host
			out.URL.Path = "/" + c.policy.Relation
			out.Header.Del("X-SBI-Read-Consistency")
			return c.transport.RoundTrip(out)
		}
	}
}

func (p *ReadPool) cooldown(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var until time.Time
	for i := range p.gateways {
		g := &p.gateways[i]
		if g.probe {
			continue
		}
		if !now.Before(g.until) {
			return 0
		}
		if until.IsZero() || g.until.Before(until) {
			until = g.until
		}
	}
	if until.IsZero() {
		return 0
	}
	return min(250*time.Millisecond, until.Sub(now))
}
