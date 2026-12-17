package hareadcache

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Separate bounded read-only lanes for the opt-in, fixed commerce projection.
// Never accept a SQL expression, column name, or host from a request.
type orderReplica struct {
	pipe                             *orderPipe
	pool                             *pgxpool.Pool
	inflight, until                  atomic.Int64
	calls, failures, waitUS, queryUS atomic.Uint64
}
type orderReplicas struct {
	admission    *lane
	nodes        []*orderReplica
	turn         atomic.Uint64
	slots        chan struct{}
	rejected     atomic.Uint64
	primaryReads atomic.Uint64
}

func (c *Proxy) EnableOrderReplicas(ctx context.Context, dsns string) error {
	invalid := errors.New("invalid commerce replica configuration")
	if c.orders == nil || c.replicas != nil || c.policy.Relation != "sbi_products" {
		return invalid
	}
	configs := []*pgxpool.Config{}
	seen := map[string]bool{}
	for _, dsn := range strings.Split(strings.TrimSpace(dsns), "\n") {
		dsn = strings.TrimSpace(dsn)
		u, err := url.Parse(dsn)
		if err != nil || (u.Scheme != "postgresql" && u.Scheme != "postgres") || u.Hostname() == "" || u.Fragment != "" {
			return invalid
		}
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(query["sslmode"]) != 1 || query.Get("sslmode") != "verify-full" {
			return invalid
		}
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			return invalid
		}
		cc := cfg.ConnConfig
		if cc.Database != "postgres" || cc.User != "sbi_order_reader" || cc.TLSConfig == nil || cc.TLSConfig.InsecureSkipVerify || len(cc.Fallbacks) > 0 || seen[cc.Host] {
			return invalid
		}
		seen[cc.Host] = true
		cc.RuntimeParams = map[string]string{"search_path": "pg_catalog", "default_transaction_read_only": "on", "timezone": "UTC", "application_name": "sbi_order_reader", "statement_timeout": "750ms"}
		cc.ConnectTimeout = time.Second
		cc.DefaultQueryExecMode = pgx.QueryExecModeExec
		cfg.MinConns = 0
		cfg.MaxConns = orderSessions
		if c.p6 {
			cfg.AfterConnect = prepareOrders
		}
		cfg.MaxConnLifetime = 15 * time.Minute
		configs = append(configs, cfg)
	}
	if len(configs) < 2 || len(configs) > 3 {
		return invalid
	}
	r := &orderReplicas{slots: make(chan struct{}, 640)}
	for _, cfg := range configs {
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			for _, n := range r.nodes {
				n.pool.Close()
			}
			return invalid
		}
		r.nodes = append(r.nodes, &orderReplica{pool: pool})
	}
	if c.p6 {
		for _, n := range r.nodes {
			n.startPipe(ctx)
		}
	}
	c.replicas = r
	return nil
}
func (c *Proxy) CloseOrderReplicas() {
	for _, n := range c.replicas.nodes {
		if n.pipe != nil {
			n.pipe.cancel()
			n.pipe.workers.Wait()
		}
		n.pool.Close()
	}
}

func (r *orderReplicas) stats() map[string]any {
	m := map[string]any{"primary_reads": r.primaryReads.Load(), "rejected": r.rejected.Load(), "pending": len(r.slots)}
	for i, n := range r.nodes {
		stats := map[string]any{"active": n.inflight.Load(), "calls": n.calls.Load(), "failed": n.failures.Load(), "wait_us": n.waitUS.Load(), "query_us": n.queryUS.Load(), "cooldown": n.until.Load() > time.Now().UnixNano()}
		if p := n.pipe; p != nil {
			stats["flushes"] = p.flushes.Load()
			stats["pipelined"] = p.pipelined.Load()
			stats["expired"] = p.expired.Load()
			stats["sessions"] = orderSessions
		}
		m[fmt.Sprint(i)] = stats
	}
	return m
}
func (r *orderReplicas) pick(skip *orderReplica) *orderReplica {
	start := int(r.turn.Add(1) % uint64(len(r.nodes)))
	now := time.Now().UnixNano()
	var best *orderReplica
	for i := range r.nodes {
		n := r.nodes[(i+start)%len(r.nodes)]
		if n == skip || n.until.Load() > now {
			continue
		}
		if best == nil || n.inflight.Load() < best.inflight.Load() {
			best = n
		}
	}
	return best
}

// The extended-query batch runs in one implicit transaction. Local role and
// claims expire at Sync, including after an error. Check freshness inside it.
func (n *orderReplica) fetch(ctx context.Context, sub, claims string) ([]byte, error) {
	n.inflight.Add(1)
	defer n.inflight.Add(-1)
	n.calls.Add(1)
	if n.pipe != nil {
		return n.pipe.read(ctx, sub, claims)
	}
	start := time.Now()
	conn, err := n.pool.Acquire(ctx)
	n.waitUS.Add(uint64(time.Since(start).Microseconds()))
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	b := new(pgx.Batch)
	b.Queue("SET LOCAL ROLE authenticated")
	b.Queue("SELECT set_config('request.method','GET',true), set_config('request.jwt.claims',$1,true)", claims)
	b.Queue("SELECT sbi_read_guard.require_fresh_replica()")
	var data []byte
	b.Queue(`SELECT coalesce(json_agg(o),'[]'::json) FROM (
 SELECT * FROM public.sbi_orders WHERE customer=$1::uuid ORDER BY placed_at DESC LIMIT 10
 ) o`, sub).QueryRow(func(row pgx.Row) error { return row.Scan(&data) })
	start = time.Now()
	err = conn.SendBatch(ctx, b).Close()
	n.queryUS.Add(uint64(time.Since(start).Microseconds()))
	return data, err
}

func (r *orderReplicas) read(ctx context.Context, sub, auth string, fallback func(context.Context) ([]byte, bool)) ([]byte, bool) {
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		r.rejected.Add(1)
		return nil, false
	}
	parts := strings.Split(auth, ".")
	if len(parts) != 3 {
		return nil, false
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// Retain the outer hard bound on all pending readers, including those
	// queued here. The same one-second deadline covers admission and SQL.
	if g := r.admission; g != nil {
		if !g.acquire(ctx) {
			r.rejected.Add(1)
			return nil, false
		}
		defer g.returnOrderPermit()
	}
	var skip *orderReplica
	for attempt := 0; attempt < 3; {
		n := r.pick(skip)
		if n == nil {
			if fallback != nil && ctx.Err() == nil && r.pick(nil) == nil {
				r.primaryReads.Add(1)
				return fallback(ctx)
			}
			// Backpressure during a brief WAL replay spike. No connection is held.
			select {
			case <-ctx.Done():
				return nil, false
			case <-time.After(20 * time.Millisecond):
			}
			skip = nil
			continue
		}
		attempt++
		data, err := n.fetch(ctx, sub, string(claims))
		if err == nil {
			return data, true
		}
		if err == errOrderCooling {
			skip = n
			attempt--
			continue
		}
		n.failures.Add(1)
		var dbErr *pgconn.PgError
		if ctx.Err() != nil || (errors.As(err, &dbErr) && dbErr.Code != "PT503" && dbErr.Code != "40001" && dbErr.Code != "57P01") {
			break
		}
		pause := 200 * time.Millisecond
		if dbErr != nil && dbErr.Code == "PT503" {
			pause = 20 * time.Millisecond
			if n.pipe != nil {
				// Avoid sending an entire pipeline back into the same WAL gap.
				pause *= time.Duration(attempt + 1)
			}
		}
		n.until.Store(time.Now().Add(pause).UnixNano())
		skip = n
		if attempt == 3 && fallback != nil && ctx.Err() == nil {
			r.primaryReads.Add(1)
			return fallback(ctx)
		}
	}
	return nil, false
}

func orderHeaders(count int) http.Header {
	interval := "*/*"
	if count > 0 {
		interval = fmt.Sprintf("0-%d/*", count-1)
	}
	h := http.Header{}
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Range", interval)
	h.Set("Content-Profile", "public")
	h.Set("Range-Unit", "items")
	h.Set("Cache-Control", "private, no-store")
	return h
}
