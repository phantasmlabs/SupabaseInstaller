package hareadcache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Only the explicitly installed commerce fixture accepts delegated identities.
// Each seat runs one assembler and a fixed budget of writer sessions.
const (
	batchSize       = 64
	busyBody        = `{"message":"batch queue full"}`
	unavailableBody = `{"code":"P0002","message":"query returned no rows","details":null,"hint":null}`
	conflictBody    = `{"code":"23505","message":"order id conflict","details":null,"hint":null}`
	batchWindow     = 2 * time.Millisecond
	batchMaxWait    = time.Second
	batchSQL        = "SELECT status FROM sbi_readcache.buy_batch($1::text[], $2::integer[], $3::text[])"
)

type purchase struct {
	customer, oid string
	sku           int32
	ctx           context.Context
	queued        time.Time
	result        chan string
}

type Batch struct {
	combiner                          *writeCombiner
	workerConfig                      *pgx.ConnConfig
	owner                             *Proxy
	p6, protected, sharded            bool
	size                              int
	ctx                               context.Context
	input                             chan purchase
	jobs                              chan []purchase
	admitted, rejected                atomic.Uint64
	calls, rows, failed               atomic.Uint64
	committed, conflicts, unavailable atomic.Uint64
	queueUS, sqlUS                    atomic.Uint64
}

func NewBatch(ctx context.Context, dsn string) (*Batch, error) {
	return newBatch(ctx, dsn, false)
}

func newBatch(ctx context.Context, dsn string, protected bool) (*Batch, error) {
	return newBatchMode(ctx, dsn, protected, false, false)
}

func newBatchMode(ctx context.Context, dsn string, protected, p6, sharded bool) (*Batch, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || dsn == "" || cfg.Database != "postgres" || cfg.User != "sbi_batch_writer" || cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify {
		return nil, errors.New("batch writer requires dedicated role and verify-full TLS")
	}
	for _, alt := range cfg.Fallbacks {
		if alt.TLSConfig == nil || alt.TLSConfig.InsecureSkipVerify {
			return nil, errors.New("insecure batch writer fallback")
		}
	}
	cfg.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
	cfg.ConnectTimeout = 2 * time.Second
	cfg.RuntimeParams["search_path"] = "pg_catalog"
	cfg.RuntimeParams["application_name"] = "sbi_batch_writer"
	b := startBatchQueue(ctx, protected, p6, sharded)
	if sharded {
		b.workerConfig = cfg
	}
	for range b.sessions() {
		go b.worker(cfg.Copy())
	}
	return b, nil
}

// With dedicated order readers, use fewer simultaneous commits against
// the same inventory and invalidation rows. Preserve the old budget elsewhere.
func (b *Batch) sessions() int {
	if b.p6 && b.protected {
		if b.sharded {
			return 1
		} // Preserve the two-session budget across both writers.
		return 2
	}
	return 3
}

const protectedP6Size = 32

func newBatchQueue(ctx context.Context) *Batch {
	return batchQueue(ctx, false)
}

func batchQueue(ctx context.Context, protected bool) *Batch {
	return batchQueueMode(ctx, protected, false)
}

func batchQueueMode(ctx context.Context, protected, p6 bool) *Batch {
	return startBatchQueue(ctx, protected, p6, false)
}

func startBatchQueue(ctx context.Context, protected, p6, sharded bool) *Batch {
	size, depth := batchSize, 256
	if protected {
		// Smaller bursts bound WAL pressure. Keep a finite backlog so a
		// temporary sync wait need not reject the next arrival immediately.
		size, depth = 24, 512
		if p6 {
			size = protectedP6Size
		}
	}
	b := &Batch{ctx: ctx, sharded: sharded, size: size, p6: p6, protected: protected, input: make(chan purchase, depth), jobs: make(chan []purchase)}
	go b.assemble()
	return b
}

func (b *Batch) Stats() map[string]uint64 {
	stats := map[string]uint64{
		"queued":      uint64(len(b.input)),
		"admitted":    b.admitted.Load(),
		"rejected":    b.rejected.Load(),
		"calls":       b.calls.Load(),
		"rows":        b.rows.Load(),
		"failed":      b.failed.Load(),
		"committed":   b.committed.Load(),
		"conflicts":   b.conflicts.Load(),
		"unavailable": b.unavailable.Load(),
		"queue_us":    b.queueUS.Load(),
		"sql_us":      b.sqlUS.Load(),
	}
	if peer := b.combiner; peer != nil {
		stats["forwarded"] = peer.forwarded.Load()
		stats["forward_unknown"] = peer.unknown.Load()
		stats["received"] = peer.received.Load()
	}
	return stats
}

// Amortize synchronous flushes only after a busy group. The previous
// fill is local to one assembler, and a quiet batch resets the window.
func (b *Batch) window(previous int) time.Duration {
	if !b.p6 || !b.protected {
		return batchWindow
	}
	// Evenly split arrivals need longer to amortize the same synchronous
	// flush. Retain a short window at idle and debit any queue time below.
	if b.combiner != nil {
		return batchWindow + time.Duration(min(previous/8, 4))*time.Millisecond
	}
	if b.sharded && previous >= 2 {
		return time.Duration(min(4+previous/3, 8)) * time.Millisecond
	}
	return batchWindow + time.Duration(min(previous/6, 2))*time.Millisecond
}

func (b *Batch) assemble() {
	previous := 0
	defer close(b.jobs)
	for {
		group := make([]purchase, 0, b.size)
		select {
		case <-b.ctx.Done():
			return
		case p := <-b.input:
			group = append(group, p)
		}
		limit := b.size
		// Configuration is published before the first input is sent.
		if b.combiner != nil {
			limit = batchSize
		}
		window := b.window(previous)
		if b.p6 {
			// A queued request already spent part of the collection window
			// behind another batch. Coalesce the ready backlog without paying
			// for another timer or extending the oldest request's deadline.
			ready := min(len(b.input), limit-len(group))
			for range ready {
				group = append(group, <-b.input)
			}
			window -= time.Since(group[0].queued)
		}
		if window > 0 && len(group) < limit {
			timer := time.NewTimer(window)
		collect:
			for len(group) < limit {
				select {
				case <-b.ctx.Done():
					timer.Stop()
					return
				case p := <-b.input:
					group = append(group, p)
				case <-timer.C:
					break collect
				}
			}
			timer.Stop()
		}
		select {
		case <-b.ctx.Done():
			return
		case b.jobs <- group:
			previous = len(group)
		}
	}
}

func (b *Batch) worker(cfg *pgx.ConnConfig) {
	var conn *pgx.Conn
	disconnect := func() {
		if conn != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			conn.Close(ctx)
			conn = nil
		}
	}
	defer disconnect()
	for group := range b.jobs {
		b.execute(group, func(ctx context.Context, customers []string, skus []int32, oids []string) ([]string, error) {
			if conn == nil || conn.IsClosed() {
				var err error
				conn, err = pgx.ConnectConfig(ctx, cfg)
				if err != nil {
					return nil, err
				}
			}
			rows, err := conn.Query(ctx, batchSQL, customers, skus, oids)
			if err != nil {
				disconnect()
				return nil, err
			}
			// CollectRows consumes the entire implicit transaction including its
			// completion. A lost acknowledgement must never trigger a second write.
			statuses, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				// A demoted writer can keep a usable, read-only connection.
				// Re-select a writable host only for the next independent batch.
				disconnect()
			}
			return statuses, err
		})
	}
}

func (b *Batch) execute(group []purchase, run func(context.Context, []string, []int32, []string) ([]string, error)) {
	now := time.Now()
	active := group[:0]
	customers := make([]string, 0, len(group))
	skus := make([]int32, 0, len(group))
	oids := make([]string, 0, len(group))
	for _, p := range group {
		wait := now.Sub(p.queued)
		if p.ctx.Err() != nil || wait > batchMaxWait {
			b.rejected.Add(1)
			p.result <- "busy"
			continue
		}
		b.queueUS.Add(uint64(wait.Microseconds()))
		active = append(active, p)
		customers = append(customers, p.customer)
		skus = append(skus, p.sku)
		oids = append(oids, p.oid)
	}
	if len(active) == 0 {
		return
	}
	b.calls.Add(1)
	b.rows.Add(uint64(len(active)))
	ctx, cancel := context.WithTimeout(b.ctx, 4*time.Second)
	defer cancel()
	statuses, err := run(ctx, customers, skus, oids)
	b.sqlUS.Add(uint64(time.Since(now).Microseconds()))
	complete := err == nil && len(statuses) == len(active)
	for _, s := range statuses {
		if s != "ok" && s != "unavailable" && s != "conflict" {
			complete = false
		}
	}
	// Fence every affected session before making any receipt visible.
	// Lost acknowledgements also fence the local cache, never repeat the SQL.
	// The committed event stream performs cross-seat eviction as usual.
	if c := b.owner; c != nil && c.orders != nil {
		c.mu.Lock()
		var evictions uint64
		for i, p := range active {
			if !complete || statuses[i] == "ok" {
				delete(c.orders.slots, p.customer)
				evictions++
			}
		}
		c.mu.Unlock()
		c.orders.invalidations.Add(evictions)
	}
	for i, p := range active {
		if !complete {
			b.failed.Add(1)
			p.result <- "unknown"
			continue
		}
		switch statuses[i] {
		case "ok":
			b.committed.Add(1)
		case "unavailable":
			b.unavailable.Add(1)
		case "conflict":
			b.conflicts.Add(1)
		}
		p.result <- statuses[i]
	}
}

// Match only the canonical fixture payload. Unknown fields, duplicate keys,
// alternate syntax or custom request semantics follow the PostgREST path.
var buyBody = regexp.MustCompile(`^\{"sku":([1-9][0-9]{0,9}),"oid":"([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})"\}$`)

func (c *Proxy) serveBatch(w http.ResponseWriter, r *http.Request) bool {
	b := c.batch
	if b == nil || c.policy.Relation != "sbi_products" || len(c.policy.Secret) < 32 ||
		r.Method != http.MethodPost || r.URL.Path != "/rest/v1/rpc/sbi_buy" || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.Opaque != "" || r.URL.User != nil || r.URL.Fragment != "" ||
		r.Body == nil || r.ContentLength < 1 || r.ContentLength > 128 || len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 || r.Header.Get("Content-Type") != "application/json" {
		return false
	}
	for name, v := range r.Header {
		if len(v) != 1 {
			return false
		}
		switch name {
		case combinedHop:
			if !c.P0 || b.combiner == nil || b.combiner.endpoint != "" || v[0] != "1" {
				return false
			}
		case "Authorization", "Content-Type", "User-Agent":
		case "Content-Length":
			if v[0] != strconv.FormatInt(r.ContentLength, 10) {
				return false
			}
		case "Accept":
			if v[0] != "*/*" && v[0] != "application/json" {
				return false
			}
		case "Accept-Encoding":
			if v[0] != "identity" && v[0] != "gzip" {
				return false
			}
		default:
			return false
		}
	}
	c.mu.Lock()
	ready := c.ready
	c.mu.Unlock()
	if !ready {
		return false
	}
	sub := c.subject(r.Header.Get("Authorization"), time.Now().Unix())
	if !orderCustomer.MatchString(sub) {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 129))
	r.Body.Close()
	if err != nil || int64(len(body)) != r.ContentLength {
		http.Error(w, "invalid body", 400)
		return true
	}
	match := buyBody.FindSubmatch(body)
	if match == nil || !decimalInRange(string(match[1]), 2147483647) {
		r.Body = io.NopCloser(bytes.NewReader(body))
		return false
	}
	sku, _ := strconv.ParseInt(string(match[1]), 10, 32)
	oid := string(match[2])
	if c.P0 {
		peer := b.combiner
		digit, _ := strconv.ParseUint(oid[35:], 16, 4)
		if peer == nil || peer.shard != int(sku%2) || int(digit%2) != peer.shard {
			return false
		}
		if peer.endpoint != "" {
			writePurchaseResult(w, oid, c.forwardPurchase(r, sub, oid, body))
			return true
		}
		if r.Header.Get(combinedHop) == "1" {
			peer.received.Add(1)
		}
	}
	p := purchase{customer: sub, sku: int32(sku), oid: oid, queued: time.Now(), ctx: r.Context(), result: make(chan string, 1)}
	status := "busy"
	select {
	case b.input <- p:
		b.admitted.Add(1)
		select {
		case <-r.Context().Done():
			return true
		case <-b.ctx.Done():
			status = "unknown"
		case status = <-p.result:
		}
	default:
		b.rejected.Add(1)
	}
	writePurchaseResult(w, oid, status)
	return true
}
func writePurchaseResult(w http.ResponseWriter, oid, status string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	switch status {
	case "ok":
		w.Header().Set("Content-Profile", "public")
		w.Header().Set("Content-Range", "0-0/*")
		io.WriteString(w, strconv.Quote(oid))
	case "conflict":
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, conflictBody)
	case "unavailable":
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, unavailableBody)
	case "busy":
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, busyBody)
	default:
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"message":"unknown commit status, verify order id"}`)
	}
}
