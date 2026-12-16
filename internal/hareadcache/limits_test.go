package hareadcache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type limitOrigin func(*http.Request) (*http.Response, error)

func (f limitOrigin) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLimitsIndependentFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLimits(1, 1)
		calls := make(chan string, 4)
		tr := l.Wrap(limitOrigin(func(r *http.Request) (*http.Response, error) {
			calls <- r.URL.Path
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}))
		do := func(method, path string) *http.Response {
			res, err := tr.RoundTrip(httptest.NewRequest(method, path, nil))
			if err != nil || res.StatusCode != 200 {
				t.Errorf("%s: %v %v", path, res, err)
			}
			return res
		}
		first := do("GET", "/a")
		if <-calls != "/a" {
			t.Fatal("unexpected first call")
		}
		for _, p := range []string{"/b", "/c"} {
			go func() { do("HEAD", p).Body.Close() }()
			synctest.Wait()
		}
		if n := l.Stats()["read"]; n.Waiting != 2 || n.Active != 1 {
			t.Fatal(n)
		}
		do("POST", "/buy").Body.Close()
		if <-calls != "/buy" {
			t.Fatal("writes blocked by reads")
		}
		io.ReadAll(first.Body)
		synctest.Wait()
		first.Body.Close()
		if <-calls != "/b" || <-calls != "/c" {
			t.Fatal("waiters served out of order")
		}
		if n := l.Stats()["read"]; n.Active != 0 || n.Waiting != 0 || n.Queued != 2 {
			t.Fatal(n)
		}
	})
}

type closeProbe bool

func (p *closeProbe) Read([]byte) (int, error) { return 0, io.EOF }
func (p *closeProbe) Close() error             { *p = true; return nil }

func TestLimitsQueueBoundsCancellationAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLimits(0, 1)
		tr := l.Wrap(limitOrigin(func(*http.Request) (*http.Response, error) {
			t.Error("rejected write reached origin")
			return nil, errors.New("unexpected dispatch")
		}))
		if !l.write.acquire(t.Context()) {
			t.Fatal("no first permit")
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan bool, maxWaiting)
		for range maxWaiting {
			go func() { done <- l.write.acquire(ctx) }()
		}
		synctest.Wait()
		request := func() {
			var body closeProbe
			r := httptest.NewRequest("POST", "/buy", &body)
			res, err := tr.RoundTrip(r)
			if err != nil || res.StatusCode != 503 || res.Header.Get("Retry-After") != "1" || !body {
				t.Fatalf("response=%v err=%v closed=%v", res, err, body)
			}
		}
		start := time.Now()
		request()
		if !time.Now().Equal(start) {
			t.Fatal("full queue must reject immediately")
		}
		cancel()
		for range maxWaiting {
			if <-done {
				t.Fatal("canceled waiter admitted")
			}
		}
		request()
		if time.Since(start) != maxQueueTime {
			t.Fatal("queue deadline missed")
		}
		l.write.release(0, false)
		if n := l.Stats()["write"]; n.Active != 0 || n.Waiting != 0 || n.Rejected != 2 {
			t.Fatal(n)
		}
	})
}

func TestLimitsFeedbackAndRecovery(t *testing.T) {
	l := NewLimits(8, 16)
	g := l.read
	now := time.Now()
	for range 10 {
		for range 7 {
			g.adjust(now, 90*time.Millisecond, false)
		}
		now = now.Add(sampleWindow)
		g.adjust(now, time.Millisecond, false)
	}
	if g.Limit != 2 || l.write.Limit != 16 {
		t.Fatal(l.Stats())
	}
	for range 12 {
		now = now.Add(sampleWindow)
		g.adjust(now, time.Millisecond, false)
	}
	if g.Limit != 8 {
		t.Fatal("healthy window failed to recover", l.Stats())
	}
	now = now.Add(sampleWindow)
	g.adjust(now, time.Millisecond, true)
	if g.Limit != 6 || g.Overloads != 1 {
		t.Fatal(l.Stats())
	}
}

func TestLimitsNoRetry(t *testing.T) {
	calls := 0
	l := NewLimits(0, 2)
	errOrigin := errors.New("origin failed")
	tr := l.Wrap(limitOrigin(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, errOrigin
		}
		return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
	}))
	r := httptest.NewRequest("POST", "/buy", nil)
	if _, err := tr.RoundTrip(r); err != errOrigin {
		t.Fatal(err)
	}
	if res, err := tr.RoundTrip(r); err != nil || res.StatusCode != 503 {
		t.Fatal(res, err)
	}
	if s := l.Stats()["write"]; s.Active != 0 || s.Overloads != 2 || calls != 2 {
		t.Fatal(s, calls)
	}
	if NewLimits(0, 0).Wrap(tr) != tr || (*Limits)(nil).Wrap(tr) != tr {
		t.Fatal("disabled wrapper changed transport")
	}
}
