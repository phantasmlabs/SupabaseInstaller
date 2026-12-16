package hareadcache

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func exerciseCache(t *testing.T, origin http.HandlerFunc) (*Proxy, func() int) {
	t.Helper()
	srv := httptest.NewServer(origin)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	p := testPolicyFixture()
	c := New(t.Context(), u, p, "test", time.Second, nil)
	c.Ready(true)
	return c, func() int {
		req := policyRequest(p)
		req.Header.Set("Authorization", policyToken(p.Secret, policyHeader, strings.Replace(policyClaims, "200", "4102444800", 1)))
		w := httptest.NewRecorder()
		c.ServeHTTP(w, req)
		return w.Code
	}
}

func TestMergeAndFence(t *testing.T) {
	var calls atomic.Int32
	c, get := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":18}]`)
	})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if get() != 200 {
				t.Error("GET failed")
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 || c.merged.Load() == 0 {
		t.Fatal("cold requests not coalesced", calls.Load())
	}
	c.Invalidate("19")
	get()
	if calls.Load() != 1 {
		t.Fatal("unrelated update invalidated page")
	}
	c.Invalidate("18")
	get()
	c.Invalidate("")
	get()
	c.Ready(false)
	get()
	get()
	c.Ready(true)
	get()
	if calls.Load() != 6 {
		t.Fatal("missing invalidation", calls.Load())
	}
}

func TestChangeDuringFill(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c, get := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-finish
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":12}]`)
	})
	done := make(chan int, 1)
	go func() { done <- get() }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no fill")
	}
	c.Invalidate("12")
	close(finish)
	if <-done != 200 || get() != 200 || calls.Load() != 2 {
		t.Fatal("stale response reused")
	}
}

func TestUnshareableResponses(t *testing.T) {
	for _, h := range []string{"Set-Cookie", "Cache-Control", "Vary", "X-Private"} {
		var calls atomic.Int32
		_, get := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set(h, "private")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"id":1}]`)
		})
		if get() != 200 || get() != 200 || calls.Load() != 2 {
			t.Fatal(h)
		}
	}
}

func TestOldOrTamperedEntries(t *testing.T) {
	c, _ := exerciseCache(t, func(w http.ResponseWriter, r *http.Request) {})
	now := time.Now().UnixNano()
	for _, at := range []int64{now - int64(time.Minute), now + int64(time.Minute)} {
		if c.remember("k", &page{At: at}) {
			t.Fatal("invalid timestamp")
		}
	}
	p := &page{At: now, IDs: []string{"30"}}
	c.Invalidate("30")
	if c.remember("k", p) {
		t.Fatal("stale L2 fill accepted")
	}
	if string(c.mac("x", []byte("foo"))) == string(c.mac("y", []byte("foo"))) {
		t.Fatal("not key bound")
	}
}
