package hareadcache

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	orderAlice = "12345678-1234-1234-1234-123456789abc"
	orderBob   = "12345678-1234-1234-1234-123456789abd"
)

func orderRequest(sub, session string) *http.Request {
	p := testPolicyFixture()
	r := policyRequest(p)
	r.URL.Path = "/rest/v1/sbi_orders"
	r.URL.RawQuery = orderQuery
	claims := strings.NewReplacer("user-a", sub, "200", "4102444800", `"iat":100`, `"iat":100,"session":"`+session+`"`).Replace(policyClaims)
	r.Header.Set("Authorization", policyToken(p.Secret, policyHeader, claims))
	return r
}

func TestOrderCacheOwnerSessionAndReadiness(t *testing.T) {
	var calls atomic.Int32
	bob := orderRequest(orderBob, "a").Header.Get("Authorization")
	c, _ := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		owner := orderAlice
		if r.Header.Get("Authorization") == bob {
			owner = orderBob
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"customer":"%s","id":%d}]`, owner, calls.Add(1))
	})
	if c.serveOrders(httptest.NewRecorder(), orderRequest(orderAlice, "a")) {
		t.Fatal("must be explicitly enabled")
	}
	c.orders = newOrderCache()
	get := func(sub, session string, n int) {
		t.Helper()
		w := httptest.NewRecorder()
		if !c.serveOrders(w, orderRequest(sub, session)) || w.Code != 200 || w.Body.String() != fmt.Sprintf(`[{"customer":"%s","id":%d}]`, sub, n) || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("unexpected response %d %s", w.Code, w.Body)
		}
	}
	get(orderAlice, "a", 1)
	get(orderBob, "a", 2)
	get(orderAlice, "a", 1)
	get(orderAlice, "b", 3)
	c.InvalidateOrder(orderAlice)
	get(orderBob, "a", 2)
	get(orderAlice, "b", 4)
	c.InvalidateOrder("")
	get(orderBob, "a", 5)
	c.Ready(false)
	if c.serveOrders(httptest.NewRecorder(), orderRequest(orderBob, "a")) {
		t.Fatal("used cache during disconnect")
	}
	c.Ready(true)
	get(orderBob, "a", 6)
	c.orders.slots[orderBob].deadline = time.Now().Add(-time.Second)
	get(orderBob, "a", 7)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("Authorization", r.Header.Get("Authorization")+"x") },
		func(r *http.Request) { r.Header.Add("Cookie", "sid=b") },
		func(r *http.Request) { r.Header.Set("X-SBI-Read-Consistency", "strong") },
		func(r *http.Request) { r.URL.RawQuery += "&customer=eq." + orderBob },
		func(r *http.Request) { r.Method = "POST" },
	} {
		r := orderRequest(orderBob, "a")
		change(r)
		if c.serveOrders(httptest.NewRecorder(), r) {
			t.Fatal("unexpected private cache access")
		}
	}
	if calls.Load() != 7 || c.orders.hits.Load() != 2 || len(c.pages) != 0 {
		t.Fatal("incorrect cache accounting or public publication")
	}
}

func TestOrderFenceAndCoalesce(t *testing.T) {
	var calls atomic.Int32
	begin, release := make(chan struct{}), make(chan struct{})
	c, _ := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(begin)
			<-release
		}
		if n == 2 {
			time.Sleep(50 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"customer":"%s","id":%d}]`, orderAlice, n)
	})
	c.orders = newOrderCache()
	get := func(n int) {
		w := httptest.NewRecorder()
		if !c.serveOrders(w, orderRequest(orderAlice, "a")) || !strings.Contains(w.Body.String(), fmt.Sprintf(`"id":%d`, n)) {
			t.Errorf("stale result: %s", w.Body)
		}
	}
	var old, fresh sync.WaitGroup
	old.Go(func() { get(1) })
	<-begin
	c.InvalidateOrder(orderAlice)
	for range 16 {
		fresh.Go(func() { get(2) })
	}
	fresh.Wait()
	close(release)
	old.Wait()
	get(2)
	if calls.Load() != 2 || c.orders.merged.Load() == 0 {
		t.Fatal("missing coalescing")
	}
}

func TestOrderRejectsWrongOwnerAndNeverCachesErrors(t *testing.T) {
	var calls atomic.Int32
	c, _ := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"customer":"%s"}]`, orderBob)
	})
	c.orders = newOrderCache()
	for _, status := range []int{503, 502, 502} {
		w := httptest.NewRecorder()
		if !c.serveOrders(w, orderRequest(orderAlice, "a")) || w.Code != status || strings.Contains(w.Body.String(), orderBob) {
			t.Fatal("unsafe upstream body")
		}
	}
	if calls.Load() != 3 {
		t.Fatal("cached error")
	}
}

func TestOrderP6SessionBoundAndEmptyResult(t *testing.T) {
	var calls atomic.Int32
	c, _ := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, "[]")
			return
		}
		fmt.Fprintf(w, `[{"customer":"%s","id":%d}]`, orderAlice, n)
	})
	c.EnableP6()
	c.orders = newOrderCache()
	get := func(session string) string {
		w := httptest.NewRecorder()
		if !c.serveOrders(w, orderRequest(orderAlice, session)) || w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal("unexpected order response", w.Code)
		}
		return w.Body.String()
	}
	if get("a") != "[]" || !strings.Contains(get("b"), `"id":2`) || get("a") != "[]" {
		t.Fatal("session crossed or not cached")
	}
	get("c")
	if c.orders.slots[orderAlice].other.other != nil || !strings.Contains(get("a"), `"id":4`) {
		t.Fatal("session chain not bounded")
	}
	c.InvalidateOrder(orderAlice)
	get("c")
	get("a")
	if calls.Load() != 6 {
		t.Fatal("owner invalidation did not fence all sessions", calls.Load())
	}
}

type observedWait struct {
	context.Context
	once  sync.Once
	ready *sync.WaitGroup
}

func (w *observedWait) Done() <-chan struct{} {
	w.once.Do(w.ready.Done)
	return w.Context.Done()
}

func TestOrderP6InvalidatedWaitersShareOneRefill(t *testing.T) {
	var calls atomic.Int32
	start, release := make(chan struct{}), make(chan struct{})
	c, _ := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(start)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"customer":"%s","id":%d}]`, orderAlice, n)
	})
	c.EnableP6()
	c.orders = newOrderCache()
	var clients, waiting sync.WaitGroup
	read := func(r *http.Request, want int) {
		w := httptest.NewRecorder()
		if !c.serveOrders(w, r) || !strings.Contains(w.Body.String(), fmt.Sprintf(`"id":%d`, want)) {
			t.Errorf("unexpected %s", w.Body)
		}
	}
	clients.Go(func() { read(orderRequest(orderAlice, "a"), 1) })
	<-start
	for range 24 {
		waiting.Add(1)
		clients.Go(func() {
			r := orderRequest(orderAlice, "a")
			read(r.WithContext(&observedWait{Context: r.Context(), ready: &waiting}), 2)
		})
	}
	waiting.Wait()
	c.InvalidateOrder(orderAlice)
	close(release)
	clients.Wait()
	if calls.Load() != 2 {
		t.Fatal("unexpected refill count", calls.Load())
	}
}
