package hareadcache

import (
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
	slots                               map[string]*orderSlot
	hits, merged, origin, invalidations atomic.Uint64
}

type orderSlot struct {
	token    [sha256.Size]byte
	deadline time.Time
	done     chan struct{}
	result   *page
}

func newOrderCache() *orderCache {
	return &orderCache{slots: make(map[string]*orderSlot)}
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
	sub := c.policy.subject(auth, now.Unix())
	if !orderCustomer.MatchString(sub) {
		return false
	}
	fingerprint := sha256.Sum256([]byte(auth))
	c.mu.Lock()
	if !c.ready {
		c.mu.Unlock()
		return false
	}
	slot := o.slots[sub]
	if slot != nil && slot.token == fingerprint && now.Before(slot.deadline) {
		if slot.result != nil {
			p := slot.result
			c.mu.Unlock()
			o.hits.Add(1)
			send(w, p)
			return true
		}
		c.mu.Unlock()
		select {
		case <-r.Context().Done():
			return true
		case <-slot.done:
		}
		c.mu.Lock()
		valid := c.ready && o.slots[sub] == slot && slot.result != nil && time.Now().Before(slot.deadline)
		c.mu.Unlock()
		if !valid {
			// A commit detached this flight. Keep a fresh read in the same
			// bounded lane instead of flooding the generic origin pool.
			if c.replicas != nil && r.Context().Err() == nil {
				c.mu.Lock()
				ready := c.ready
				c.mu.Unlock()
				if ready && c.policy.subject(auth, time.Now().Unix()) == sub {
					o.origin.Add(1)
					c.fetchOrders(w, r, sub, auth, nil)
					return true
				}
			}
			return false
		}
		o.merged.Add(1)
		send(w, slot.result)
		return true
	}
	if slot == nil && len(o.slots) >= 2048 {
		for k := range o.slots {
			delete(o.slots, k)
			break
		}
	}
	slot = &orderSlot{token: fingerprint, deadline: now.Add(min(c.ttl, 2*time.Second)), done: make(chan struct{})}
	o.slots[sub] = slot
	c.mu.Unlock()

	// Invalidation detaches the slot, fencing any outstanding fill or waiter.
	var result *page
	defer func() {
		c.mu.Lock()
		if o.slots[sub] == slot {
			if result == nil || !c.ready || !time.Now().Before(slot.deadline) {
				delete(o.slots, sub)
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

func (c *Proxy) fetchOrders(w http.ResponseWriter, r *http.Request, sub, auth string, result **page) bool {
	var b []byte
	var h http.Header
	if c.replicas != nil {
		var ok bool
		b, ok = c.replicas.read(r.Context(), sub, auth)
		if !ok {
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "order replica unavailable", 503)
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
	var rows []struct {
		Customer string `json:"customer"`
	}
	valid := json.Unmarshal(b, &rows) == nil && len(rows) <= 10
	if c.replicas != nil {
		if !valid {
			http.Error(w, "invalid order response", 502)
			return true
		}
		h = orderHeaders(len(rows))
	}
	p := &page{Header: h, Body: b}
	if valid && len(rows) > 0 {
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
	send(w, p)
	return true
}
