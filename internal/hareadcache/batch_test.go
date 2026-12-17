package hareadcache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testBuyBody = `{"sku":42,"oid":"` + orderBob + `"}`

func batchRequest(body string) *http.Request {
	r := httptest.NewRequest("POST", "/rest/v1/rpc/sbi_buy", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", orderRequest(orderAlice, "test").Header.Get("Authorization"))
	return r
}

func TestBatchEligibility(t *testing.T) {
	c := &Proxy{batch: &Batch{ctx: t.Context()}, ready: true, policy: testPolicyFixture()}
	for _, alter := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Authorization") },
		func(r *http.Request) { r.Header.Set("Authorization", r.Header.Get("Authorization")+"x") },
		func(r *http.Request) { r.Header.Set("Prefer", "tx=rollback") },
		func(r *http.Request) { r.Header.Set("Cookie", "session=s") },
		func(r *http.Request) { r.Header.Add("Content-Type", "application/json") },
		func(r *http.Request) { r.URL.RawQuery = "select=*" },
		func(r *http.Request) { r.Method = "PATCH" },
		func(r *http.Request) { r.URL.Path += "/" },
		func(r *http.Request) { r.Header.Set("Content-Length", "3") },
	} {
		r := batchRequest(testBuyBody)
		alter(r)
		if c.serveBatch(httptest.NewRecorder(), r) {
			t.Fatal("unknown request batched")
		}
	}
	for _, body := range []string{strings.Replace(testBuyBody, "42", "42,\"sku\":43", 1), strings.Replace(testBuyBody, "42", "2147483648", 1), testBuyBody + " ", testBuyBody + testBuyBody} {
		r := batchRequest(body)
		if c.serveBatch(httptest.NewRecorder(), r) {
			t.Fatal("unexpected body admitted")
		}
		if b, err := io.ReadAll(r.Body); err != nil || string(b) != body {
			t.Fatal("bypass consumed request")
		}
	}
	c.ready = false
	if c.serveBatch(httptest.NewRecorder(), batchRequest(testBuyBody)) {
		t.Fatal("offline")
	}
	c.ready = true
	w := httptest.NewRecorder()
	if !c.serveBatch(w, batchRequest(testBuyBody)) || w.Code != 503 || c.batch.rejected.Load() != 1 {
		t.Fatal("unbounded queue")
	}
}

func TestBatchHandler(t *testing.T) {
	b := newBatchQueue(t.Context())
	c := &Proxy{batch: b, ready: true, policy: testPolicyFixture()}
	for status, code := range map[string]int{"ok": 200, "unavailable": 500, "conflict": 409, "unknown": 502, "busy": 503} {
		r := batchRequest(testBuyBody)
		w := httptest.NewRecorder()
		done := make(chan bool, 1)
		go func() { done <- c.serveBatch(w, r) }()
		select {
		case group := <-b.jobs:
			if len(group) != 1 || group[0].customer != orderAlice || group[0].sku != 42 || group[0].oid != orderBob {
				t.Fatal(group)
			}
			group[0].result <- status
		case <-time.After(time.Second):
			t.Fatal("not batched")
		}
		if !<-done || w.Code != code || code == 200 && w.Body.String() != `"`+orderBob+`"` {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestBatchFenceAndNoRetry(t *testing.T) {
	b := &Batch{ctx: t.Context()}
	item := func() purchase { return purchase{ctx: t.Context(), queued: time.Now(), result: make(chan string, 1)} }
	a, x, d := item(), item(), item()
	x.queued = x.queued.Add(-2 * batchMaxWait)
	a.customer = "first"
	d.customer = "last"
	b.execute([]purchase{a, x, d}, func(ctx context.Context, customers []string, skus []int32, oids []string) ([]string, error) {
		if len(customers) != 2 || customers[0] != "first" || customers[1] != "last" {
			t.Fatal(customers)
		}
		return []string{"ok", "conflict"}, nil
	})
	if <-a.result != "ok" || <-x.result != "busy" || <-d.result != "conflict" {
		t.Fatal("results reordered")
	}
	for _, err := range []error{nil, errors.New("lost acknowledgement")} {
		b.execute([]purchase{a, d}, func(context.Context, []string, []int32, []string) ([]string, error) { return []string{"ok"}, err })
		if <-a.result != "unknown" || <-d.result != "unknown" {
			t.Fatal("partial completion reported")
		}
	}
	if b.Stats()["calls"] != 3 || b.failed.Load() != 4 || b.rows.Load() != 6 || b.rejected.Load() != 1 {
		t.Fatal(b.Stats())
	}
}

func TestBatchRoleAndTLS(t *testing.T) {
	for _, dsn := range []string{"", "postgresql://authenticator@localhost/postgres?sslmode=verify-full", "postgresql://sbi_batch_writer@localhost/other?sslmode=verify-full", "postgresql://sbi_batch_writer@localhost/postgres?sslmode=require"} {
		if _, err := NewBatch(t.Context(), dsn); err == nil {
			t.Fatal("accepted non-dedicated writer or weak TLS")
		}
	}
}

func TestBatchP6InvalidateBeforeReceipt(t *testing.T) {
	for _, tc := range []struct {
		status  string
		success bool
		evict   bool
	}{
		{"ok", true, true}, {"unknown", false, true}, {"conflict", true, false}, {"unavailable", true, false},
	} {
		c := &Proxy{orders: newOrderCache()}
		c.orders.slots[orderAlice] = &orderSlot{other: &orderSlot{}}
		c.orders.slots[orderBob] = &orderSlot{}
		b := &Batch{ctx: t.Context(), owner: c, p6: true}
		p := purchase{customer: orderAlice, ctx: t.Context(), queued: time.Now(), result: make(chan string, 1)}
		b.execute([]purchase{p}, func(context.Context, []string, []int32, []string) ([]string, error) {
			if !tc.success {
				return nil, errors.New("lost response")
			}
			return []string{tc.status}, nil
		})
		if <-p.result != tc.status || (c.orders.slots[orderAlice] == nil) != tc.evict || c.orders.slots[orderBob] == nil || b.calls.Load() != 1 {
			t.Fatal("incorrect invalidation", tc)
		}
	}
}

func TestBatchP6DrainReadyQueueInOrder(t *testing.T) {
	b := &Batch{ctx: t.Context(), p6: true, size: 3, input: make(chan purchase, 5), jobs: make(chan []purchase)}
	for i := range 5 {
		b.input <- purchase{sku: int32(i), queued: time.Now().Add(-batchWindow)}
	}
	go b.assemble()
	var next int32
	for _, want := range []int{3, 2} {
		select {
		case group := <-b.jobs:
			if len(group) != want {
				t.Fatal("wrong batch size", len(group))
			}
			for _, p := range group {
				if p.sku != next {
					t.Fatal("reordered")
				}
				next++
			}
		case <-time.After(time.Second):
			t.Fatal("no group")
		}
	}
}

func TestP6WriterBudget(t *testing.T) {
	for _, tc := range []struct {
		protected, p6         bool
		sessions, size, depth int
	}{
		{false, false, 3, 64, 256}, {true, false, 3, 24, 512}, {false, true, 3, 64, 256}, {true, true, 2, 32, 512},
	} {
		b := batchQueueMode(t.Context(), tc.protected, tc.p6)
		if b.sessions() != tc.sessions || b.size != tc.size || cap(b.input) != tc.depth {
			t.Fatalf("wrong budget for %+v", tc)
		}
	}
}

func TestSynchronousBatchWindow(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, protected := range []bool{false, true} {
			b := &Batch{protected: protected, p6: enabled}
			for _, previous := range []int{0, 5, 6, 11, 12, 32, 0} {
				want := batchWindow
				if enabled && protected {
					switch {
					case previous >= 12:
						want += 2 * time.Millisecond
					case previous >= 6:
						want += time.Millisecond
					}
				}
				if got := b.window(previous); got != want {
					t.Fatalf("p6=%v protected=%v previous=%d got=%v want=%v", enabled, protected, previous, got, want)
				}
			}
		}
	}
}
