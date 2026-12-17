package hareadcache

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProjectionFences(t *testing.T) {
	req := orderRequest(orderAlice, "a")
	token := sha256.Sum256([]byte(req.Header.Get("Authorization")))
	var shards []*Proxy
	for range 2 {
		c := &Proxy{P0: true, ShardPrimary: &url.URL{Scheme: "http", Host: "primary"}, policy: testPolicyFixture(), ready: true, ttl: time.Minute, orders: newOrderCache(), replicas: &orderReplicas{slots: make(chan struct{})}}
		c.EnableP6()
		shards = append(shards, c)
	}
	replace := func(i, n int) {
		shards[i].orders.install(orderAlice, &orderSlot{token: token, deadline: time.Now().Add(time.Minute), result: parseShardOrders([]byte(shardOrderBody(i, orderAlice, n)), orderAlice)}, true)
	}
	read := func(r *http.Request, code int) string {
		t.Helper()
		w := httptest.NewRecorder()
		ServeShardOrders(w, r, shards)
		if w.Code != code {
			t.Fatalf("got %d want %d", w.Code, code)
		}
		return w.Body.String()
	}
	replace(0, 10)
	replace(1, 10)
	first := read(req, 200)
	m := shards[0].orders.find(orderAlice, token).projection
	if m == nil || read(req, 200) != first || m != shards[0].orders.find(orderAlice, token).projection {
		t.Fatal("no projection reuse")
	}
	if shards[0].orders.projectionHits.Load() != 1 || shards[0].orders.projectionBuilds.Load() != 1 {
		t.Fatal("incorrect projection accounting")
	}
	read(orderRequest(orderAlice, "other"), 503)
	read(orderRequest(orderBob, "a"), 503)
	for _, i := range []int{1, 0} {
		shards[i].InvalidateOrder(orderAlice)
		read(req, 503)
		replace(i, 0)
		if read(req, 200) == first {
			t.Fatal("stale top ten")
		}
		replace(i, 10)
		if read(req, 200) != first {
			t.Fatal("source page replacement missed")
		}
		shards[i].orders.find(orderAlice, token).deadline = time.Now()
		read(req, 503)
		replace(i, 10)
		shards[i].Ready(false)
		read(req, 503)
		shards[i].Ready(true)
		replace(i, 10)
	}
}

func postgresRows() string {
	var rows []string
	for i := 0; i < 10; i++ {
		rows = append(rows, fmt.Sprintf(`{"id":"00000000-1234-1234-1234-%012d","customer":"%s","product":%d,"amount":100,"placed_at":"2026-12-16T01:00:%02d.124+00:00"}`, i, orderAlice, 2*(i+1), 59-i))
	}
	return "[" + strings.Join(rows, ", \n ") + "]"
}

func TestProjectionDatabaseRows(t *testing.T) {
	body := postgresRows()
	fast, slow := projectDatabaseRows([]byte(body), orderAlice), parseShardOrders([]byte(body), orderAlice)
	if fast == nil || slow == nil || len(fast.orderRows) != 10 {
		t.Fatal("expected all rows")
	}
	for i, row := range fast.orderRows {
		ref := slow.orderRows[i]
		if row.Product != ref.Product || row.Customer != ref.Customer || !row.Placed.Equal(ref.Placed) || !bytes.Equal(row.raw, ref.raw) {
			t.Fatal("changed database JSON or merge order")
		}
	}
	for _, bad := range []string{body + "x", strings.Replace(body, orderAlice, orderBob, 1), strings.Replace(body, "100,", "0100,", 1), strings.Replace(body, "59.124", "00.123", 1), strings.Replace(body, "100,", "0,", 1), strings.Replace(body, "\"product\":2,", "\"product\":0,", 1)} {
		if projectDatabaseRows([]byte(bad), orderAlice) != nil {
			t.Fatal("unexpectedly accepted corrupted order page")
		}
	}
}
