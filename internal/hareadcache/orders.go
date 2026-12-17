package hareadcache

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"
)

// Only this authenticated, owner-filtered projection can be reused. The
// listener must attest the table, RLS and triggers before Ready(true).
const orderQuery = "order=placed_at.desc&limit=10"

var orderCustomer = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

// One slot per UUID, bound to the complete bearer fingerprint. Switching
// sessions cannot reuse another session's authorization or in-flight result.
// All map and slot accesses are serialized by Proxy.mu.
type orderCache struct {
	projectionHits, projectionBuilds    atomic.Uint64
	slots                               map[string]*orderSlot
	hits, merged, origin, invalidations atomic.Uint64
}

type orderSlot struct {
	token    [sha256.Size]byte
	deadline time.Time
	done     chan struct{}
	result   *page
	other    *orderSlot // P6 retains at most one other session per subject.
	failed   bool
	// A projection is owned by the first shard slot. Its lifetime cannot
	// exceed that of either source page, even if a watcher clears its map.
	projection *orderProjection
}

func newOrderCache() *orderCache {
	return &orderCache{slots: make(map[string]*orderSlot)}
}

// The map uses a single subject key so an invalidation always removes both
// sessions and their outstanding fills in O(1). Never chain older sessions.
func (o *orderCache) find(sub string, token [sha256.Size]byte) *orderSlot {
	s := o.slots[sub]
	if s != nil && s.token != token {
		s = s.other
		if s != nil && s.token != token {
			return nil
		}
	}
	return s
}

func (o *orderCache) install(sub string, slot *orderSlot, keepSession bool) {
	if old := o.slots[sub]; old != nil && keepSession {
		if old.token == slot.token {
			slot.other = old.other
		} else {
			old.other = nil
			slot.other = old
		}
	}
	o.slots[sub] = slot
}

func (o *orderCache) discard(sub string, slot *orderSlot) {
	if o.slots[sub] != slot {
		o.slots[sub].other = nil
	} else if slot.other != nil {
		o.slots[sub] = slot.other
	} else {
		delete(o.slots, sub)
	}
}

func (o *orderCache) clear() { clear(o.slots) }

func (c *Proxy) InvalidateOrder(subject string) {
	if c.orders == nil {
		return
	}
	c.orders.invalidations.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !orderCustomer.MatchString(subject) {
		c.orders.clear()
		return
	}
	delete(c.orders.slots, subject)
}

// A false return leaves the request untouched for the ordinary gateway path.
func (c *Proxy) serveOrders(w http.ResponseWriter, r *http.Request) bool {
	o := c.orders
	if o == nil || r.URL.Path != "/rest/v1/sbi_orders" || r.URL.RawQuery != orderQuery || !c.policy.mayRead(r, "sbi_orders") {
		return false
	}
	auth := r.Header.Get("Authorization")
	now := time.Now()
	sub := c.subject(auth, now.Unix())
	if !orderCustomer.MatchString(sub) {
		return false
	}
	return c.serveAuthorizedOrders(w, r, sub, auth, sha256.Sum256([]byte(auth)), now)
}

func (c *Proxy) serveAuthorizedOrders(w http.ResponseWriter, r *http.Request, sub, auth string, fingerprint [sha256.Size]byte, now time.Time) bool {
	o := c.orders
	// A commit can detach the flight while many readers are waiting. Rejoin a
	// fresh flight once rather than sending every waiter to the replica pool.
	retried := false
again:
	c.mu.Lock()
	if !c.ready {
		c.mu.Unlock()
		return false
	}
	slot := o.find(sub, fingerprint)
	if slot != nil && now.Before(slot.deadline) {
		if slot.result != nil {
			p := slot.result
			c.mu.Unlock()
			o.hits.Add(1)
			sendOrder(w, p)
			return true
		}
		c.mu.Unlock()
		select {
		case <-r.Context().Done():
			return true
		case <-slot.done:
		}
		c.mu.Lock()
		valid := c.ready && o.find(sub, fingerprint) == slot && slot.result != nil && time.Now().Before(slot.deadline)
		c.mu.Unlock()
		if !valid {
			if c.p6 {
				now = time.Now()
				if r.Context().Err() != nil {
					return true
				}
				if c.subject(auth, now.Unix()) != sub {
					return false
				}
				if !retried && !slot.failed {
					retried = true
					goto again
				}
				if c.replicas != nil {
					// Two consecutive commits can fence both flights. Fall back
					// once to the bounded reader without publishing a cache entry.
					if retried && !slot.failed {
						c.mu.Lock()
						ready := c.ready
						c.mu.Unlock()
						if ready {
							o.origin.Add(1)
							return c.fetchOrders(w, r, sub, auth, nil)
						}
					}
					orderUnavailable(w)
					return true
				}
				return false
			}
			// A commit detached this flight. Keep a fresh read in the same
			// bounded lane instead of flooding the generic origin pool.
			if c.replicas != nil && r.Context().Err() == nil {
				c.mu.Lock()
				ready := c.ready
				c.mu.Unlock()
				if ready && c.subject(auth, time.Now().Unix()) == sub {
					o.origin.Add(1)
					c.fetchOrders(w, r, sub, auth, nil)
					return true
				}
			}
			return false
		}
		o.merged.Add(1)
		sendOrder(w, slot.result)
		return true
	}
	if o.slots[sub] == nil && len(o.slots) >= 2048 {
		for k := range o.slots {
			delete(o.slots, k)
			break
		}
	}
	slot = &orderSlot{token: fingerprint, deadline: now.Add(min(c.ttl, 2*time.Second)), done: make(chan struct{})}
	o.install(sub, slot, c.p6)
	c.mu.Unlock()

	// Invalidation detaches the slot, fencing any outstanding fill or waiter.
	var result *page
	defer func() {
		c.mu.Lock()
		if o.find(sub, fingerprint) == slot {
			if result == nil || !c.ready || !time.Now().Before(slot.deadline) {
				slot.failed = result == nil
				o.discard(sub, slot)
			} else {
				slot.result = result
			}
		}
		close(slot.done)
		c.mu.Unlock()
	}()
	o.origin.Add(1)
	return c.fetchOrders(w, r, sub, auth, &result)
}

func orderUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "order replica unavailable", 503)
}

func (c *Proxy) fetchOrders(w http.ResponseWriter, r *http.Request, sub, auth string, result **page) bool {
	var b []byte
	var h http.Header
	if c.replicas != nil {
		var ok bool
		var fallback func(context.Context) ([]byte, bool)
		if c.ShardPrimary != nil {
			fallback = func(ctx context.Context) ([]byte, bool) { return c.primaryOrders(ctx, auth) }
		}
		b, ok = c.replicas.read(r.Context(), sub, auth, fallback)
		if !ok {
			orderUnavailable(w)
			return true
		}
	} else {
		req := r.Clone(r.Context())
		req.RequestURI = ""
		req.URL.Scheme, req.URL.Host = c.origin.Scheme, c.origin.Host
		req.Host = c.origin.Host
		req.Header.Set("Accept-Encoding", "identity")
		res, err := c.transport.RoundTrip(req)
		if err != nil {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return true
		}
		defer res.Body.Close()
		h = pageHeaders(res)
		if h == nil || res.ContentLength > 8192 {
			forward(w, res)
			return true
		}
		b, err = io.ReadAll(io.LimitReader(res.Body, 8193))
		if err != nil || int64(len(b)) != res.ContentLength {
			http.Error(w, "incomplete response", http.StatusBadGateway)
			return true
		}
		h.Set("Cache-Control", "private, no-store")
	}
	if c.ShardPrimary != nil {
		var p *page
		if c.P0 {
			p = projectDatabaseRows(b, sub)
		}
		if p == nil {
			p = parseShardOrders(b, sub)
		}
		if p == nil {
			orderUnavailable(w)
			return true
		}
		if result != nil {
			*result = p
		}
		sendOrder(w, p)
		return true
	}
	type owner struct {
		Customer string `json:"customer"`
	}
	var rows []owner
	if c.p6 {
		rows = make([]owner, 0, 10)
	}
	valid := json.Unmarshal(b, &rows) == nil && len(rows) <= 10
	if c.p6 && (!valid || rows == nil) {
		http.Error(w, "invalid order response", http.StatusBadGateway)
		return true
	}
	if c.replicas != nil {
		if !valid {
			http.Error(w, "invalid order response", 502)
			return true
		}
		h = orderHeaders(len(rows))
	}
	p := &page{Header: h, Body: b}
	if valid && (len(rows) > 0 || c.p6) {
		for _, row := range rows {
			if row.Customer != sub {
				http.Error(w, "unexpected order owner", http.StatusBadGateway)
				return true
			}
		}
		if result != nil && len(b) <= 8192 {
			*result = p
		}
	}
	sendOrder(w, p)
	return true
}
