package haedge

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"
	"time"
)

func waitQueue(t *testing.T, e *Edge, n int, held string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		e.mu.Lock()
		match := e.waiters.Len() == n && e.held == held
		e.mu.Unlock()
		if match {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("expected %d queued and held seat %q", n, held)
}

func edgeRequest(e *Edge, ctx context.Context, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", path, nil))
	return w
}

func TestEdgeQueueDrainAndCancel(t *testing.T) {
	e := testEdge(t)
	e.limits = Limits{MaxPerSeat: 1, MaxQueue: 2, QueueTimeout: 4 * time.Second}
	e.refresh(t.Context())
	for _, seat := range []string{"A", "C"} {
		e.routes[seat] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(seat)) })
		got, code := e.admit(t.Context(), false)
		if code != 200 || got != seat {
			t.Fatal(got, code)
		}
	}
	if w := edgeRequest(e, t.Context(), "/readyz"); w.Code != 200 {
		t.Fatal("saturation broke readiness")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan *httptest.ResponseRecorder, 1)
	second := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- edgeRequest(e, ctx, "/storage/v1/object") }()
	waitQueue(t, e, 1, "")
	go func() { second <- edgeRequest(e, t.Context(), "/auth/v1/user") }()
	waitQueue(t, e, 2, "")
	if w := edgeRequest(e, t.Context(), "/rest/v1/items"); w.Code != 429 || w.Header().Get("Retry-After") != "1" {
		t.Fatal("queue overflow", w.Code)
	}
	cancel()
	if w := <-first; w.Body.Len() != 0 {
		t.Fatal("forwarded canceled request")
	}
	waitQueue(t, e, 1, "")
	held := make(chan error, 1)
	go func() { held <- e.change(t.Context(), "hold", "A") }()
	waitQueue(t, e, 1, "A")
	e.finish("A")
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	waitQueue(t, e, 1, "A")
	e.finish("C")
	if w := <-second; w.Code != 200 || w.Body.String() != "C" {
		t.Fatal("forwarded to held upstream", w.Code, w.Body.String())
	}
	waitQueue(t, e, 0, "A")
	if e.inflight != 0 {
		t.Fatal("capacity leak")
	}
}

func TestEdgeQueueTimeoutAndHealthLoss(t *testing.T) {
	e := testEdge(t)
	e.limits = Limits{MaxInflight: 1, MaxQueue: 1, QueueTimeout: 20 * time.Millisecond}
	e.refresh(t.Context())
	seat, code := e.admit(t.Context(), false)
	if code != 200 {
		t.Fatal(code)
	}
	defer e.finish(seat)
	start := time.Now()
	if w := edgeRequest(e, t.Context(), "/functions/v1/health"); w.Code != 429 || time.Since(start) < e.limits.QueueTimeout {
		t.Fatal("missing timeout", w.Code)
	}
	waitQueue(t, e, 0, "")
	e.limits.QueueTimeout = 3 * time.Second
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() { reply <- edgeRequest(e, t.Context(), "/rest/v1/") }()
	waitQueue(t, e, 1, "")
	e.probe = func(context.Context, string) bool { return false }
	e.refresh(t.Context())
	if w := <-reply; w.Code != 503 {
		t.Fatal("stale route", w.Code)
	}
}

func TestEdgeQueueFIFO(t *testing.T) {
	e := testEdge(t)
	e.limits = Limits{MaxInflight: 1, MaxQueue: 4, QueueTimeout: 2 * time.Second}
	e.refresh(t.Context())
	seat, _ := e.admit(t.Context(), false)
	order := make(chan string, 4)
	for _, s := range []string{"A", "C"} {
		e.routes[s] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { order <- r.URL.Path })
	}
	for i, path := range []string{"/rest/v1/one", "/rest/v1/two", "/rest/v1/three"} {
		go edgeRequest(e, t.Context(), path)
		waitQueue(t, e, i+1, "")
	}
	e.finish(seat)
	for _, want := range []string{"/rest/v1/one", "/rest/v1/two", "/rest/v1/three"} {
		select {
		case got := <-order:
			if got != want {
				t.Fatal(got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("queued request stuck")
		}
	}
}

type probeTransport func(*http.Request) (*http.Response, error)

func (p probeTransport) RoundTrip(req *http.Request) (*http.Response, error) { return p(req) }

func TestEdgeOptionalServiceProbes(t *testing.T) {
	dir := testEdge(t).dir
	e, err := NewWithLimits(dir, strings.Repeat("b", 32), "AB", Limits{ProbeStorage: true, ProbeAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	for seat, route := range e.routes {
		route.(*httputil.ReverseProxy).Transport = probeTransport(func(r *http.Request) (*http.Response, error) {
			code := 200
			if seat == "A" && r.URL.Path == "/storage/v1/status" || seat == "B" && r.URL.Path == "/auth/v1/health" {
				code = 503
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
	}
	e.refresh(t.Context())
	if w := edgeRequest(e, t.Context(), "/readyz"); w.Code != 503 {
		t.Fatal("admitted unhealthy app seat", w.Code)
	}
}

func TestWindowAcrossServicesAndSeats(t *testing.T) {
	e := testEdge(t)
	e.limits.MaxRPS = 2
	e.refresh(t.Context())
	for _, seat := range []string{"A", "C"} {
		e.routes[seat] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(seat)) })
	}
	for _, tc := range []struct {
		path, body string
		code       int
	}{
		{"/auth/v1/signup", "A", 200}, {"/readyz", "", 200}, {"/storage/v1/object", "C", 200},
		{"/rest/v1/items", "", 429}, {"/functions/v1/health", "", 429}, {"/readyz", "", 200},
	} {
		w := edgeRequest(e, t.Context(), tc.path)
		if w.Code != tc.code || w.Body.String() != tc.body || tc.code == 429 && w.Header().Get("Retry-After") != "1" {
			t.Fatal(tc, w)
		}
	}
	if e.inflight != 0 || e.active["A"] != 0 || e.active["C"] != 0 {
		t.Fatal("rate rejection leaked seat capacity")
	}
}

func TestWindowRolling(t *testing.T) {
	var window dispatchWindow
	start := time.Now()
	for _, tc := range []struct {
		at int
		ok bool
	}{{0, true}, {700, true}, {999, false}, {1000, true}, {1200, false}, {1699, false}, {1700, true}, {1700, false}} {
		if window.allow(start.Add(time.Duration(tc.at)*time.Millisecond), 2) != tc.ok {
			t.Fatal(tc)
		}
	}
}

func TestAdmissionUpdatePreservesLiveWork(t *testing.T) {
	e := testEdge(t)
	e.refresh(t.Context())
	policy := Limits{MaxInflight: 1, MaxQueue: 1, QueueTimeout: 3 * time.Second}
	if err := e.UpdateAdmission(policy); err != nil {
		t.Fatal(err)
	}
	first, status := e.admit(t.Context(), false)
	if status != 200 {
		t.Fatal(status)
	}
	defer e.finish(first)
	admitted := make(chan string, 1)
	go func() { seat, _ := e.admit(t.Context(), false); admitted <- seat }()
	waitQueue(t, e, 1, "")
	if e.UpdateAdmission(Limits{MaxRPS: 1}) == nil {
		t.Fatal("changed project rate")
	}
	policy.MaxInflight = 2
	if err := e.UpdateAdmission(policy); err != nil {
		t.Fatal(err)
	}
	select {
	case second := <-admitted:
		if second == "" {
			t.Fatal("lost queued request")
		}
		defer e.finish(second)
	case <-time.After(time.Second):
		t.Fatal("queue was not woken")
	}
	if e.UpdateAdmission(Limits{MaxInflight: 1}) != nil {
		t.Fatal("limit change rejected")
	}
	if _, code := e.admit(t.Context(), false); code != 429 || e.inflight != 2 {
		t.Fatal("did not preserve active work", code)
	}
}
