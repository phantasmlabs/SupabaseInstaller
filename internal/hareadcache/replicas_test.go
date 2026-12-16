package hareadcache

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReplicaSelectionAndCaps(t *testing.T) {
	a, b := &orderReplica{}, &orderReplica{}
	a.inflight.Store(2)
	r := &orderReplicas{nodes: []*orderReplica{a, b}}
	if r.pick(nil) != b || r.pick(b) != a {
		t.Fatal("ignores load or exclusion")
	}
	b.until.Store(time.Now().Add(time.Minute).UnixNano())
	if r.pick(nil) != a || r.pick(a) != nil {
		t.Fatal("cooldown bypassed")
	}
	b.until.Store(0)
	if r.pick(nil) != b {
		t.Fatal("did not restore")
	}
	for _, protected := range []bool{true, false} {
		q := batchQueue(t.Context(), protected)
		if protected && (q.size != 24 || cap(q.input) != 512) || !protected && (q.size != 64 || cap(q.input) != 256) {
			t.Fatal("wrong queue policy")
		}
	}
}
func TestReplicaConfig(t *testing.T) {
	c := &Proxy{orders: newOrderCache(), policy: Policy{Relation: "sbi_products"}}
	const d = "postgresql://sbi_order_reader@db-b/postgres?sslmode=verify-full"
	for _, s := range []string{d, d + "\n" + d, d + "\n" + strings.Replace(d, "db-b", "db-c", 1) + "&sslmode=disable", d + "\npostgresql://admin@db-c/postgres?sslmode=verify-full"} {
		if c.EnableOrderReplicas(t.Context(), s) == nil {
			c.CloseOrderReplicas()
			t.Fatal("invalid replica accepted")
		}
	}
	if c.EnableOrderReplicas(t.Context(), d+"\n"+strings.Replace(d, "db-b", "db-c", 1)) != nil {
		t.Fatal("valid replicas rejected")
	}
	c.CloseOrderReplicas()
}
func TestGuardRetry(t *testing.T) {
	const guard = `{"code":"PT503","message":"Replica read unavailable"}`
	for _, tt := range []struct {
		method, body string
		want         int
	}{{"GET", guard, 3}, {"GET", "service unavailable", 1}, {"POST", guard, 1}} {
		calls := 0
		c := &Proxy{ready: true, pool: &ReadPool{}, transport: limitOrigin(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 503, ContentLength: int64(len(tt.body)), Body: io.NopCloser(strings.NewReader(tt.body))}, nil
		})}
		res, err := c.catalogFetch(httptest.NewRequest(tt.method, "/", nil))
		if err != nil || calls != tt.want {
			t.Fatalf("calls %d, err %v", calls, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != tt.body {
			t.Fatal("lost original rejection")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := &Proxy{ready: true, pool: &ReadPool{}, transport: limitOrigin(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, ContentLength: int64(len(guard)), Body: io.NopCloser(strings.NewReader(guard))}, nil
	})}
	if _, err := c.catalogFetch(httptest.NewRequest("GET", "/", nil).WithContext(ctx)); err != context.Canceled {
		t.Fatal(err)
	}
}
