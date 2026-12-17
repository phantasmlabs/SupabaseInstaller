package hareadcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// On replica cooldown issue one bounded, authenticated GET to the same shard's
// writer PostgREST. The transport retains its normal read admission budget.
func (c *Proxy) primaryOrders(ctx context.Context, auth string) ([]byte, bool) {
	u := *c.ShardPrimary
	u.Path, u.RawQuery = "/sbi_orders", orderQuery
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false
	}
	r.Header.Set("Authorization", auth)
	r.Header.Set("Accept", "application/json")
	r.Header.Set("Accept-Encoding", "identity")
	res, err := c.transport.RoundTrip(r)
	if err != nil {
		return nil, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength > 8192 ||
		strings.TrimSpace(strings.SplitN(res.Header.Get("Content-Type"), ";", 2)[0]) != "application/json" {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 8193))
	return b, err == nil && len(b) <= 8192 && (res.ContentLength < 0 || int64(len(b)) == res.ContentLength)
}

// Parse only on a per-shard fill. Preserve PostgreSQL's exact JSON rather than
// converting amounts via float64 or ordering timestamps as strings.
type shardOrder struct {
	ID       string    `json:"id"`
	Customer string    `json:"customer"`
	Product  int       `json:"product"`
	Amount   int       `json:"amount"`
	Placed   time.Time `json:"placed_at"`
	raw      []byte
}

func parseShardOrders(b []byte, sub string) *page {
	if len(b) > 8192 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return nil
	}
	rows := make([]shardOrder, 0, 10)
	for d.More() {
		if len(rows) == 10 {
			return nil
		}
		var row shardOrder
		start := d.InputOffset()
		if d.Decode(&row) != nil || row.Customer != sub || !orderCustomer.MatchString(row.ID) ||
			row.Placed.IsZero() || row.Product <= 0 || row.Amount <= 0 ||
			len(rows) > 0 && row.Placed.After(rows[len(rows)-1].Placed) {
			return nil
		}
		row.raw = bytes.TrimLeft(b[start:d.InputOffset()], ", \r\t\n")
		rows = append(rows, row)
	}
	if t, err := d.Token(); err != nil || t != json.Delim(']') || len(bytes.TrimSpace(b[d.InputOffset():])) != 0 {
		return nil
	}
	return &page{Body: b, Header: orderHeaders(len(rows)), orderRows: rows}
}

// The order query uses json_agg on the fixture's immutable column layout.
// A strict fast path avoids per-row decoder state and copies on this common
// form. Noncanonical formatting falls back to full JSON validation.
func projectDatabaseRows(b []byte, sub string) *page {
	if len(b) > 8192 || len(sub) != 36 || len(b) < 2 || b[0] != '[' {
		return nil
	}
	rest := b[1:]
	rows := make([]shardOrder, 0, 10)
	for len(rows) < 10 {
		start := rest
		var ok bool
		rest, ok = bytes.CutPrefix(rest, []byte(`{"id":"`))
		if !ok || len(rest) < 36 || !orderCustomer.Match(rest[:36]) {
			return nil
		}
		// ID and amount are validated here but preserved verbatim in raw.
		rest, ok = bytes.CutPrefix(rest[36:], []byte(`","customer":"`))
		if !ok || len(rest) < 36 || string(rest[:36]) != sub {
			return nil
		}
		rest, ok = bytes.CutPrefix(rest[36:], []byte(`","product":`))
		if !ok {
			return nil
		}
		product, rest2, ok := bytes.Cut(rest, []byte(`,"amount":`))
		if !ok || !decimalInRange(string(product), 2147483647) {
			return nil
		}
		sku, _ := strconv.Atoi(string(product))
		amount, rest3, ok := bytes.Cut(rest2, []byte(`,"placed_at":"`))
		if !ok || !decimalInRange(string(amount), 2147483647) || sku <= 0 || amount[0] == '0' {
			return nil
		}
		timestamp, next, ok := bytes.Cut(rest3, []byte(`"}`))
		if !ok || len(timestamp) > 40 || bytes.IndexAny(timestamp, `"\`) >= 0 {
			return nil
		}
		t, err := time.Parse(time.RFC3339Nano, string(timestamp))
		if err != nil || t.IsZero() || len(rows) > 0 && t.After(rows[len(rows)-1].Placed) {
			return nil
		}
		rows = append(rows, shardOrder{Product: sku, Customer: sub, Placed: t, raw: start[:len(start)-len(next)]})
		if len(next) == 1 && next[0] == ']' {
			return &page{Body: b, Header: orderHeaders(len(rows)), orderRows: rows}
		}
		if len(next) < 2 || next[0] != ',' {
			return nil
		}
		rest = bytes.TrimLeft(next[1:], " \n\t\r")
	}
	return nil
}

// Never store a projection in a separate, unbounded map. The owning slot
// already tracks the user, bearer, TTL and this shard's exact source page.
type orderProjection struct {
	peer, merged *page
}

// Suppress individual shard responses and errors until both pages validate.
type shardResult struct {
	p *page
	h http.Header
}

func (s *shardResult) Header() http.Header {
	if s.h == nil {
		s.h = make(http.Header)
	}
	return s.h
}
func (*shardResult) WriteHeader(int)             {}
func (*shardResult) Write(b []byte) (int, error) { return len(b), nil }

func sendOrder(w http.ResponseWriter, p *page) {
	if s, ok := w.(*shardResult); ok {
		s.p = p
		return
	}
	send(w, p)
}

// ServeShardOrders accepts only the explicit eventual projection. Each shard
// retains its own invalidation fence and fingerprint-bound cache. The projected top ten
// is reusable only when both immutable source pages are still current.
func ServeShardOrders(w http.ResponseWriter, r *http.Request, shards []*Proxy) {
	if len(shards) != 2 || shards[0] == shards[1] || r == nil || r.URL == nil || r.URL.RawQuery != orderQuery {
		orderUnavailable(w)
		return
	}
	auth := r.Header.Get("Authorization")
	key := sha256.Sum256([]byte(auth))
	now := time.Now()
	var sub string
	var results [2]shardResult
	var model *orderProjection
	for i, c := range shards {
		if c == nil || c.ShardPrimary == nil || c.orders == nil || c.replicas == nil || !c.p6 || !c.policy.mayRead(r, "sbi_orders") {
			orderUnavailable(w)
			return
		}
		owner := c.subject(auth, now.Unix())
		if !orderCustomer.MatchString(owner) || i != 0 && owner != sub {
			orderUnavailable(w)
			return
		}
		sub = owner
		c.mu.Lock()
		if slot := c.orders.find(sub, key); c.ready && slot != nil && now.Before(slot.deadline) {
			results[i].p = slot.result
			if i == 0 && c.P0 {
				model = slot.projection
			}
		}
		c.mu.Unlock()
		if results[i].p != nil {
			c.orders.hits.Add(1)
		}
	}
	p0 := shards[0].P0 && shards[1].P0
	if p0 && model != nil && results[0].p != nil && results[1].p == model.peer {
		shards[0].orders.projectionHits.Add(1)
		send(w, model.merged)
		return
	}
	read := func(i int) {
		if p0 {
			shards[i].serveAuthorizedOrders(&results[i], r, sub, auth, key, time.Now())
			return
		}
		shards[i].serveOrders(&results[i], r)
	}
	// Fan out only misses. A hit never starts a goroutine or reparses JSON.
	var wg sync.WaitGroup
	if results[0].p == nil && results[1].p == nil {
		wg.Go(func() { read(0) })
	} else if results[0].p == nil {
		read(0)
	}
	if results[1].p == nil {
		read(1)
	}
	wg.Wait()
	var pages [2][]shardOrder
	for i, res := range results {
		if res.p == nil || res.p.orderRows == nil {
			orderUnavailable(w)
			return
		}
		pages[i] = res.p.orderRows
		for _, row := range pages[i] {
			if row.Product%100%2 != i || row.Customer != sub {
				orderUnavailable(w)
				return
			}
		}
	}
	body := make([]byte, 1, 2304)
	body[0] = '['
	count := 0
	for count < 10 && len(pages[0])+len(pages[1]) > 0 {
		i := 0
		if len(pages[0]) == 0 || len(pages[1]) > 0 && pages[1][0].Placed.After(pages[0][0].Placed) {
			i = 1
		}
		if count > 0 {
			body = append(body, ',')
		}
		body = append(body, pages[i][0].raw...)
		pages[i] = pages[i][1:]
		count++
	}
	merged := &page{Body: append(body, ']'), Header: orderHeaders(count)}
	if p0 {
		c := shards[0]
		c.mu.Lock()
		if slot := c.orders.find(sub, key); c.ready && slot != nil && slot.result == results[0].p && time.Now().Before(slot.deadline) {
			c.orders.projectionBuilds.Add(1)
			slot.projection = &orderProjection{peer: results[1].p, merged: merged}
		}
		c.mu.Unlock()
	}
	send(w, merged)
}
