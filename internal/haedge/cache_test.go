package haedge

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"
)

const catalogURL = "/rest/v1/sbi_products?category=eq.4&limit=12&order=id&offset=0"

func cacheRead() *http.Request {
	r := httptest.NewRequest("GET", catalogURL, nil)
	r.Header.Set("Authorization", "Bearer synthetic")
	r.Header.Set("X-SBI-Read-Consistency", "eventual")
	return r
}

func TestCacheAfterAdmission(t *testing.T) {
	e := testEdge(t)
	if e.mayCache(cacheRead()) || e.ConfigureReadCache("") != nil || e.mayCache(cacheRead()) {
		t.Fatal("default cache enabled")
	}
	for _, relation := range []string{"schema.table", "other/route", "-bad", "123", strings.Repeat("x", 64)} {
		if e.ConfigureReadCache(relation) == nil {
			t.Fatal("accepted", relation)
		}
	}
	if err := e.ConfigureReadCache("sbi_products"); err != nil {
		t.Fatal(err)
	}
	if e.ConfigureReadCache("other") == nil {
		t.Fatal("cache changed after enrollment")
	}
	count := 0
	for _, s := range []string{"A", "C"} {
		e.cache[s].(*httputil.ReverseProxy).Transport = probeTransport(func(r *http.Request) (*http.Response, error) {
			count++
			if r.URL.Host != "read-cache-"+strings.ToLower(s)+":8081" || r.URL.RequestURI() != catalogURL || r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("X-Forwarded-For") != "" {
				t.Error("unsafe cache forwarding")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(s))}, nil
		})
	}
	call := func(want int, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		e.ServeHTTP(w, cacheRead())
		if w.Code != want || w.Body.String() != body {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	call(503, "")
	e.refresh(t.Context())
	e.held = "A"
	e.limits.MaxRPS = 1
	call(200, "C")
	call(429, "")
	e.writer = &writerMonitor{}
	call(503, "")
	if count != 1 || e.inflight != 0 {
		t.Fatal("cache escaped admission")
	}
}

func TestCacheUnsafeRequestsBypass(t *testing.T) {
	e := testEdge(t)
	if err := e.ConfigureReadCache("sbi_products"); err != nil {
		t.Fatal(err)
	}
	for _, header := range []string{"Cookie", "X-Forwarded-For", "Connection", "X-HTTP-Method-Override", "Authorization", "Prefer", "Range", "X-SBI-Read-Consistency"} {
		r := cacheRead()
		r.Header.Add(header, "unsafe")
		if e.mayCache(r) {
			t.Fatal(header)
		}
	}
	for _, f := range []func(*http.Request){
		func(r *http.Request) { r.Method = "POST" },
		func(r *http.Request) { r.Method = "HEAD" },
		func(r *http.Request) { r.URL.Path = "/rest/v1/sbi_orders" },
		func(r *http.Request) { r.Header.Del("Authorization") },
		func(r *http.Request) { r.Header.Del("X-SBI-Read-Consistency") },
		func(r *http.Request) { r.Header.Set("X-SBI-Read-Consistency", "strong") },
		func(r *http.Request) { r.URL.RawQuery += ";bad" },
		func(r *http.Request) { r.ContentLength = 1 },
	} {
		r := cacheRead()
		f(r)
		if e.mayCache(r) {
			t.Fatal("unqualified request")
		}
	}
}

func TestCacheDialFallback(t *testing.T) {
	for _, tc := range []struct {
		op   string
		want int
	}{{"dial", 200}, {"read", 502}, {"status", 503}} {
		t.Run(tc.op, func(t *testing.T) {
			e := testEdge(t)
			if err := e.ConfigureReadCache("sbi_products"); err != nil {
				t.Fatal(err)
			}
			e.refresh(t.Context())
			e.held = "A"
			calls, fallback := 0, 0
			e.cache["C"].(*httputil.ReverseProxy).Transport = probeTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if tc.op == "status" {
					return &http.Response{StatusCode: 503, Header: make(http.Header), Body: http.NoBody}, nil
				}
				return nil, &net.OpError{Op: tc.op, Net: "tcp", Err: errors.New("unavailable")}
			})
			e.routes["C"] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fallback++
				if r.Context().Err() != nil || r.Host != "example.com" || r.URL.RequestURI() != catalogURL || r.Header.Get("Authorization") != "Bearer synthetic" {
					t.Fatal("failed fallback")
				}
				w.WriteHeader(200)
			})
			w := httptest.NewRecorder()
			e.ServeHTTP(w, cacheRead())
			if w.Code != tc.want || calls != 1 || (tc.op == "dial") != (fallback == 1) || e.inflight != 0 {
				t.Fatal(w.Code, calls, fallback)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			e.cache["C"].(*httputil.ReverseProxy).ErrorHandler(httptest.NewRecorder(), cacheRead().WithContext(ctx), &net.OpError{Op: "dial", Err: errors.New("late")})
			if (tc.op == "dial") != (fallback == 1) {
				t.Fatal("replayed after cancellation")
			}
		})
	}
}

func TestCommerceOptIn(t *testing.T) {
	e := testEdge(t)
	if e.EnableCommerce() == nil || e.ConfigureReadCache("sbi_products") != nil {
		t.Fatal("expected explicit product cache")
	}
	order := cacheRead()
	order.URL.Path = "/rest/v1/sbi_orders"
	order.URL.RawQuery = "order=placed_at.desc&limit=10"
	buy := httptest.NewRequest("POST", "/rest/v1/rpc/sbi_buy", strings.NewReader("{}"))
	if e.mayCache(order) || e.mayCache(buy) || e.EnableCommerce() != nil || !e.mayCache(order) || !e.mayCache(buy) {
		t.Fatal("wrong commerce routes")
	}
	order.Header.Del("X-SBI-Read-Consistency")
	buy.URL.Path = "/rest/v1/rpc/other"
	if e.mayCache(order) || e.mayCache(buy) {
		t.Fatal("unexpected route")
	}
}
