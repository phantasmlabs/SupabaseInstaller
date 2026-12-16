package haedge

import (
	"context"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise two independent admission paths against the same TLS writer gates.
// Drive scans explicitly to put the writer transition inside an HTTP probe.
func TestDualEdgeApplicationAndWriterIsolation(t *testing.T) {
	ctx := t.Context()
	var failed [2]atomic.Bool
	var forwarded [2]atomic.Int32
	var edges [2]*Edge
	for i := range edges {
		e, err := NewWithLimits(testEdge(t).dir, strings.Repeat("a", 32), "AC", Limits{ProbeAuth: true, ProbeStorage: true})
		if err != nil {
			t.Fatal(err)
		}
		edges[i] = e
		for _, route := range e.routes {
			route.(*httputil.ReverseProxy).Transport = probeTransport(func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				switch r.URL.Path {
				case "/rest/v1/items":
					forwarded[i].Add(1)
					status = http.StatusNoContent
				case "/storage/v1/status":
					if failed[i].Load() {
						status = http.StatusServiceUnavailable
					}
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
			})
		}
	}
	left, right := edges[0], edges[1]
	active, ca := writerListeners(t, left)
	if err := right.ConfigureWriterGates(testGates, ca); err != nil {
		t.Fatal(err)
	}
	right.writer.gates = left.writer.gates
	for _, e := range edges {
		t.Cleanup(func() { e.updateWriter(ctx, nil) })
	}
	sample := func(e *Edge) {
		t.Helper()
		e.updateWriter(ctx, e.writer.sample(ctx))
	}
	check := func(i int, ready bool) {
		t.Helper()
		e := edges[i]
		before := forwarded[i].Load()
		readyStatus, apiStatus := http.StatusServiceUnavailable, http.StatusServiceUnavailable
		if ready {
			readyStatus, apiStatus = http.StatusOK, http.StatusNoContent
			before++
		}
		if got := edgeRequest(e, ctx, "/readyz").Code; got != readyStatus {
			t.Fatalf("edge %d ready=%d want %d", i, got, readyStatus)
		}
		if got := edgeRequest(e, ctx, "/rest/v1/items").Code; got != apiStatus || forwarded[i].Load() != before {
			t.Fatalf("edge %d API=%d want %d, delivered=%d want %d", i, got, apiStatus, forwarded[i].Load(), before)
		}
	}
	permit := func(e *Edge) context.Context { e.mu.Lock(); defer e.mu.Unlock(); return e.writer.permit }
	active[1].Store(true)
	for i, e := range edges {
		sample(e)
		e.refresh(ctx)
		check(i, false)
		sample(e)
		e.refresh(ctx)
		check(i, true)
	}
	original := permit(left)
	failed[0].Store(true)
	left.refresh(ctx)
	check(0, false)
	check(1, true)
	if permit(left) != original || original.Err() != nil {
		t.Fatal("application failure revoked database ownership")
	}
	failed[0].Store(false)
	left.refresh(ctx)
	check(0, false)
	left.refresh(ctx)
	check(0, true)

	// Simulate a broken gate connection visible to just one Edge.
	left.mu.Lock()
	disconnected := left.writer.current
	left.mu.Unlock()
	disconnected.close()
	select {
	case <-original.Done():
	case <-time.After(time.Second):
		t.Fatal("gate loss did not revoke local permit")
	}
	check(0, false)
	check(1, true)
	sample(left)
	sample(left)
	check(0, false)
	left.refresh(ctx)
	check(0, false)
	left.refresh(ctx)
	check(0, true)

	entered, release, done := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	probe := right.probe
	right.probe = func(ctx context.Context, seat string) bool {
		ok := probe(ctx, seat)
		entered <- struct{}{}
		select {
		case <-release:
			return ok
		case <-ctx.Done():
			return false
		}
	}
	go func() { defer close(done); right.refresh(ctx) }()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("application probe did not start")
		}
	}
	active[0].Store(true)
	for i, e := range edges {
		sample(e) // conflicting writers
		check(i, false)
	}
	active[1].Store(false)
	for i, e := range edges {
		sample(e)
		sample(e)
		check(i, false)
	}
	close(release)
	<-done
	right.probe = probe
	check(1, false)
	for i, e := range edges {
		e.refresh(ctx)
		check(i, false)
		e.refresh(ctx)
		check(i, true)
	}
}
