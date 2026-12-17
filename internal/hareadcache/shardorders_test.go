package hareadcache

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func shardOrderBody(shard int, sub string, count int) string {
	rows := make([]string, count)
	for i := range rows {
		id := i*2 + shard + 2
		rows[i] = fmt.Sprintf(`{"id":"00000000-1234-1234-1234-%012d","product":%d,"customer":"%s","amount":10,"placed_at":"2026-12-16T01:00:%02d+00:00"}`, id, id, sub, 59-id)
	}
	return "[" + strings.Join(rows, ",\n ") + "]"
}

func TestShardOrdersMergeAndAuth(t *testing.T) {
	r := orderRequest(orderAlice, "a")
	var shards []*Proxy
	var values [2]string
	for i := range 2 {
		values[i] = shardOrderBody(i, orderAlice, 10)
		replica := &orderReplica{}
		replica.until.Store(time.Now().Add(time.Hour).UnixNano())
		c := &Proxy{ShardPrimary: &url.URL{Scheme: "http", Host: "primary"}, policy: testPolicyFixture(), ready: true, ttl: time.Minute,
			orders: newOrderCache(), replicas: &orderReplicas{nodes: []*orderReplica{replica}, slots: make(chan struct{}, 1)}}
		c.EnableP6()
		c.transport = limitOrigin(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "http://primary/sbi_orders?"+orderQuery || req.Method != "GET" || req.Header.Get("Authorization") != r.Header.Get("Authorization") {
				t.Errorf("primary did not use fixed authenticated projection")
			}
			body := values[i]
			return &http.Response{StatusCode: 200, ContentLength: int64(len(body)), Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		shards = append(shards, c)
	}
	get := func(req *http.Request, want int) []shardOrder {
		t.Helper()
		w := httptest.NewRecorder()
		ServeShardOrders(w, req, shards)
		if w.Code != want {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		if want != 200 {
			if strings.Contains(w.Body.String(), orderAlice) || strings.Contains(w.Body.String(), orderBob) {
				t.Fatal("partial page leaked")
			}
			return nil
		}
		var rows []shardOrder
		if json.Unmarshal(w.Body.Bytes(), &rows) != nil || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal("invalid private response", w.Body.String())
		}
		return rows
	}
	for range 2 {
		rows := get(r, 200)
		if len(rows) != 10 {
			t.Fatal("wrong order count")
		}
		for i, row := range rows {
			if row.Product != i+2 || row.Customer != orderAlice {
				t.Fatal("wrong global order or customer", i, row)
			}
		}
	}
	for _, c := range shards {
		if c.replicas.primaryReads.Load() != 1 {
			t.Fatal("missed cached result")
		}
	}
	for _, v := range []string{shardOrderBody(1, orderBob, 1), shardOrderBody(0, orderAlice, 1), shardOrderBody(1, orderAlice, 11), "null", "[]null", "[{}]"} {
		shards[1].InvalidateOrder(orderAlice)
		values[1] = v
		get(r, 503)
	}
	values[1] = "[]"
	shards[1].InvalidateOrder(orderAlice)
	if rows := get(r, 200); len(rows) != 10 || rows[9].Product != 20 {
		t.Fatal("empty shard handled as failure")
	}
	bad := orderRequest(orderAlice, "a")
	bad.Header.Set("X-SBI-Read-Consistency", "strong")
	get(bad, 503)
	bad = orderRequest(orderAlice, "a")
	bad.URL.RawQuery += "&limit=20"
	get(bad, 503)
	bad = orderRequest(orderAlice, "a")
	bad.Header.Set("Authorization", "Bearer invalid")
	get(bad, 503)
	shards[0].Ready(false)
	get(r, 503)
}
