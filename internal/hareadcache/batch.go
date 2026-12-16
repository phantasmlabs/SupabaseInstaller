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
// One seat has a single microbatch assembler and three bounded DB sessions.
const (
	batchSize    = 64
	batchWindow  = 2 * time.Millisecond
	batchMaxWait = time.Second
	batchSQL     = "SELECT status FROM sbi_readcache.buy_batch($1::text[], $2::integer[], $3::text[])"
)

type purchase struct {
	customer, oid string
	sku           int32
	ctx           context.Context
	queued        time.Time
	result        chan string
}

type Batch struct {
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
	b := batchQueue(ctx, protected)
	for range 3 {
		go b.worker(cfg.Copy())
	}
	return b, nil
}

func newBatchQueue(ctx context.Context) *Batch {
	return batchQueue(ctx, false)
}

func batchQueue(ctx context.Context, protected bool) *Batch {
	size, depth := batchSize, 256
	if protected {
		// Smaller bursts bound WAL pressure. Keep a finite backlog so a
		// temporary sync wait need not reject the next arrival immediately.
		size, depth = 24, 512
	}
	b := &Batch{ctx: ctx, size: size, input: make(chan purchase, depth), jobs: make(chan []purchase)}
	go b.assemble()
	return b
}

func (b *Batch) Stats() map[string]uint64 {
	return map[string]uint64{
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
}

func (b *Batch) assemble() {
	defer close(b.jobs)
	for {
		group := make([]purchase, 0, b.size)
		select {
		case <-b.ctx.Done():
			return
		case p := <-b.input:
			group = append(group, p)
		}
		timer := time.NewTimer(batchWindow)
	collect:
		for len(group) < b.size {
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
		select {
		case <-b.ctx.Done():
			return
		case b.jobs <- group:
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
	sub := c.policy.subject(r.Header.Get("Authorization"), time.Now().Unix())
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
	p := purchase{customer: sub, sku: int32(sku), oid: string(match[2]), queued: time.Now(), ctx: r.Context(), result: make(chan string, 1)}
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
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	switch status {
	case "ok":
		w.Header().Set("Content-Profile", "public")
		w.Header().Set("Content-Range", "0-0/*")
		io.WriteString(w, strconv.Quote(p.oid))
	case "conflict":
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"code":"23505","message":"order id conflict","details":null,"hint":null}`)
	case "unavailable":
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"code":"P0002","message":"query returned no rows","details":null,"hint":null}`)
	case "busy":
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"message":"batch queue full"}`)
	default:
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, `{"message":"unknown commit status, verify order id"}`)
	}
	return true
}
