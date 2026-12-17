package hareadcache

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const maxPage = 64 << 10

type page struct {
	orderRows []shardOrder
	spans     []span
	At        int64
	Header    http.Header
	IDs       []string
	Body      []byte
}

type put struct {
	lease string
	key   string
	p     *page
}

type Proxy struct {
	P0                      bool
	ShardPrimary            *url.URL
	p6                      bool
	memo                    *subjectMemo
	peerMerged, peerTimeout atomic.Uint64
	guardRetries            atomic.Uint64
	pool                    *ReadPool
	replicas                *orderReplicas
	batch                   *Batch
	orders                  *orderCache
	limits                  *Limits
	stock                   map[string]int64
	updates, overlays       atomic.Uint64
	policy                  Policy
	namespace               string
	ttl                     time.Duration
	origin                  *url.URL
	pass                    *httputil.ReverseProxy
	transport               http.RoundTripper
	db                      *redis.Client
	writes                  chan put
	group                   singleflight.Group
	mu                      sync.Mutex
	ready                   bool
	reset                   int64
	pages                   map[string]*page
	changed                 map[string]int64
	size                    int
	local, shared, merged   atomic.Uint64
	miss, bypass            atomic.Uint64
	evictions, redisErrors  atomic.Uint64
	retryAt                 atomic.Int64
}

func New(ctx context.Context, target *url.URL, policy Policy, namespace string, ttl time.Duration, db *redis.Client) *Proxy {
	tr := &http.Transport{MaxIdleConns: 512, MaxIdleConnsPerHost: 512, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 35 * time.Second, DisableCompression: true}
	c := &Proxy{policy: policy, namespace: "sbi:page:v1:" + namespace + ":", ttl: ttl, db: db, transport: tr, origin: target}
	c.Ready(false)
	c.pass = &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }, Transport: tr}
	if db != nil {
		c.writes = make(chan put, 128)
		for i := 0; i < 4; i++ {
			go c.store(ctx)
		}
	}
	return c
}

func (c *Proxy) resetLocked() {
	if c.stock != nil {
		c.stock = make(map[string]int64)
	}
	c.reset = time.Now().UnixNano()
	c.pages = make(map[string]*page)
	c.changed = make(map[string]int64)
	c.size = 0
}

func (c *Proxy) Ready(ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.orders != nil {
		c.orders.clear()
	}
	c.ready = ok
	c.resetLocked()
}

func (c *Proxy) Invalidate(id string) {
	c.evictions.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "" || len(c.changed) >= 100000 {
		c.resetLocked()
		return
	}
	delete(c.stock, id)
	c.changed[id] = time.Now().UnixNano()
}

// Every hit, including shared entries and in-flight results, must postdate
// the most recent observed change to any row in this page.
func (c *Proxy) validLocked(p *page) bool {
	if !c.ready || p == nil || p.At <= c.reset {
		return false
	}
	age := time.Now().UnixNano() - p.At
	if age < 0 || age >= int64(c.ttl) {
		return false
	}
	for _, id := range p.IDs {
		if c.changed[id] >= p.At {
			return false
		}
	}
	return true
}

func (c *Proxy) lookup(key string) (*page, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pages[key]
	if !c.validLocked(p) {
		return nil, c.ready
	}
	return p, true
}

func (c *Proxy) remember(key string, p *page) bool {
	if c.orders != nil {
		p.spans = stockSpans(p.Body, len(p.IDs))
		if p.spans == nil {
			return false
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.validLocked(p) {
		return false
	}
	if old := c.pages[key]; old != nil {
		c.size -= len(old.Body)
		delete(c.pages, key)
	}
	for len(c.pages) >= 8192 || c.size+len(p.Body) > c.catalogBudget() {
		for k, v := range c.pages {
			c.size -= len(v.Body)
			delete(c.pages, k)
			break
		}
	}
	c.pages[key] = p
	c.size += len(p.Body)
	return true
}

func (c *Proxy) mac(key string, b []byte) []byte {
	h := hmac.New(sha256.New, c.policy.Secret)
	io.WriteString(h, key)
	h.Write(b)
	return h.Sum(nil)
}

func (c *Proxy) offline() {
	c.redisErrors.Add(1)
	c.retryAt.Store(time.Now().Add(time.Second).UnixNano())
}

func (c *Proxy) store(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-c.writes:
			if time.Now().UnixNano() < c.retryAt.Load() {
				continue
			}
			b, err := json.Marshal(job.p)
			if err != nil {
				continue
			}
			ttl := time.Until(time.Unix(0, job.p.At).Add(c.ttl))
			if ttl < time.Millisecond {
				continue
			}
			wire := append(c.mac(job.key, b), b...)
			if job.lease != "" {
				c.publish(ctx, job, wire, ttl)
			} else if c.db.Set(ctx, job.key, wire, ttl).Err() != nil {
				c.offline()
			}
		}
	}
}

func (c *Proxy) remote(ctx context.Context, key string) *page {
	if c.db == nil || time.Now().UnixNano() < c.retryAt.Load() {
		return nil
	}
	b, err := c.db.Get(ctx, key).Bytes()
	if err != nil {
		if err != redis.Nil && ctx.Err() == nil {
			c.offline()
		}
		return nil
	}
	return c.decode(key, b)
}

func (c *Proxy) decode(key string, b []byte) *page {
	var p page
	if len(b) <= 32 || len(b) > 2*maxPage || !hmac.Equal(c.mac(key, b[32:]), b[:32]) || json.Unmarshal(b[32:], &p) != nil || len(p.Body) > maxPage || !c.remember(key, &p) {
		return nil
	}
	c.shared.Add(1)
	return &p
}

func pageHeaders(res *http.Response) http.Header {
	if res.StatusCode != 200 || res.ContentLength < 1 || res.ContentLength > maxPage || len(res.Trailer) != 0 {
		return nil
	}
	h := make(http.Header)
	for name, v := range res.Header {
		switch name {
		case "Content-Type", "Content-Range", "Content-Location", "Range-Unit", "Content-Profile":
			if len(v) != 1 || len(v[0]) > 1024 {
				return nil
			}
			h[name] = v
		case "Date", "Server", "Content-Length", "X-Envoy-Upstream-Service-Time":
		default:
			return nil
		}
	}
	if strings.TrimSpace(strings.SplitN(h.Get("Content-Type"), ";", 2)[0]) != "application/json" {
		return nil
	}
	return h
}

func (c *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if c.batch != nil && c.serveBatch(w, r) {
		return
	}
	if c.orders != nil && c.serveOrders(w, r) {
		return
	}
	key, ok := c.policy.key(r, time.Now(), c.subject)
	if !ok {
		c.bypass.Add(1)
		c.pass.ServeHTTP(w, r)
		return
	}
	key = c.namespace + key
	cached, ready := c.lookup(key)
	if !ready {
		c.bypass.Add(1)
		c.pass.ServeHTTP(w, r)
		return
	}
	if cached != nil {
		c.local.Add(1)
		c.deliver(w, cached)
		return
	}
	// Only the leader may receive the original upstream response. An unsafe
	// or failed response is never shared, even with concurrent waiters.
	leader := false
	value, _, _ := c.group.Do(key, func() (any, error) {
		leader = true
		if p, ok := c.lookup(key); p != nil {
			c.local.Add(1)
			return p, nil
		} else if !ok {
			c.pass.ServeHTTP(w, r)
			return nil, nil
		}
		var lease string
		if c.p6 {
			p, token := c.claim(r.Context(), key)
			if p != nil {
				return p, nil
			}
			lease = token
			if r.Context().Err() != nil {
				return nil, nil
			}
		} else if p := c.remote(r.Context(), key); p != nil {
			return p, nil
		}
		c.miss.Add(1)
		req := r.Clone(r.Context())
		req.RequestURI = ""
		req.URL.Scheme, req.URL.Host = c.origin.Scheme, c.origin.Host
		req.Host = c.origin.Host
		req.Header.Set("Accept-Encoding", "identity")
		at := time.Now().UnixNano()
		res, err := c.catalogFetch(req)
		if err != nil {
			http.Error(w, "upstream unavailable", 502)
			return nil, nil
		}
		defer res.Body.Close()
		h := pageHeaders(res)
		if h == nil {
			forward(w, res)
			return nil, nil
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, maxPage+1))
		if err != nil || int64(len(b)) != res.ContentLength {
			http.Error(w, "incomplete response", 502)
			return nil, nil
		}
		p := &page{At: at, Header: h, Body: b}
		var rows []struct {
			ID int64 `json:"id"`
		}
		if json.Unmarshal(b, &rows) == nil && len(rows) > 0 && len(rows) <= 100 {
			for _, row := range rows {
				if row.ID <= 0 {
					send(w, p)
					return nil, nil
				}
				p.IDs = append(p.IDs, strconv.FormatInt(row.ID, 10))
			}
			if c.remember(key, p) {
				if !c.p6 || lease != "" {
					select {
					case c.writes <- put{key: key, p: p, lease: lease}:
					default:
					}
				}
				return p, nil
			}
		}
		send(w, p)
		return nil, nil
	})
	if p, ok := value.(*page); ok {
		if !leader {
			c.mu.Lock()
			valid := c.validLocked(p)
			c.mu.Unlock()
			if !valid {
				c.bypass.Add(1)
				c.pass.ServeHTTP(w, r)
				return
			}
			c.merged.Add(1)
		}
		c.deliver(w, p)
	} else if !leader {
		c.bypass.Add(1)
		c.pass.ServeHTTP(w, r)
	}
}

func send(w http.ResponseWriter, p *page) {
	for k, v := range p.Header {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(p.Body)))
	_, _ = w.Write(p.Body)
}

func forward(w http.ResponseWriter, res *http.Response) {
	for k, v := range res.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func (c *Proxy) Metrics(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	ready := c.ready
	n := len(c.pages)
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	m := map[string]any{"ready": ready, "entries": n, "l1": c.local.Load(), "l2": c.shared.Load(), "merged": c.merged.Load(), "origin": c.miss.Load(), "bypass": c.bypass.Load(), "invalidations": c.evictions.Load(), "redis_errors": c.redisErrors.Load()}
	if c.p6 {
		m["peer_merged"] = c.peerMerged.Load()
		m["peer_timeout"] = c.peerTimeout.Load()
	}
	if c.orders != nil {
		m["stock_updates"] = c.updates.Load()
		m["overlays"] = c.overlays.Load()
		m["limits"] = c.limits.Stats()
		if c.P0 {
			m["resource_budget"] = c.ResourceStats()
			m["projection_hits"] = c.orders.projectionHits.Load()
			m["projection_builds"] = c.orders.projectionBuilds.Load()
		}
		if c.pool != nil {
			m["read_pool"] = c.pool.Stats()
			m["guard_retries"] = c.guardRetries.Load()
		}
		if c.replicas != nil {
			m["replicas"] = c.replicas.stats()
		}
		if c.batch != nil {
			m["batch"] = c.batch.Stats()
		}
		m["order_hits"] = c.orders.hits.Load()
		m["order_origin"] = c.orders.origin.Load()
		m["order_merged"] = c.orders.merged.Load()
		m["order_invalidations"] = c.orders.invalidations.Load()
	}
	_ = json.NewEncoder(w).Encode(m)
}

// EnableBatchWriter is opt-in and must precede WatchCommerce and serving.
func (c *Proxy) EnableBatchWriter(ctx context.Context, dsn string) error {
	b, err := newBatchMode(ctx, dsn, c.replicas != nil, c.p6, c.ShardPrimary != nil)
	if err == nil {
		if c.p6 {
			b.owner = c
		}
		c.batch = b
	}
	return err
}
