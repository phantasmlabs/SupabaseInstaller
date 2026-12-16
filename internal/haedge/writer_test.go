package haedge

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

const testGates = "10.42.0.11:8003,10.42.0.12:8003,10.42.0.13:8003"

func writerFixture(t *testing.T, e *Edge) ([3]map[string][]byte, string) {
	t.Helper()
	bundle, err := hapki.IssuePostgres("sbi-ha-"+e.server, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(bundle[0]["pg-ca.crt"])
	return bundle, base64.StdEncoding.EncodeToString(block.Bytes)
}

func TestWriterConfiguration(t *testing.T) {
	e := testEdge(t)
	_, ca := writerFixture(t, e)
	if e.ConfigureWriterGates("", "") != nil || e.writer != nil {
		t.Fatal("default changed")
	}
	for _, value := range []string{"", testGates + ",", strings.Replace(testGates, "8003", "5432", 1), strings.Replace(testGates, "0.11", "0.12", 1), strings.Replace(testGates, "10.", "11.", 1)} {
		if e.ConfigureWriterGates(value, ca) == nil {
			t.Fatalf("accepted gates %s", value)
		}
	}
	for _, raw := range []string{"", "x", ca + "\n"} {
		if e.ConfigureWriterGates(testGates, raw) == nil {
			t.Fatal("bad CA accepted")
		}
	}
	e.server = strings.Repeat("b", 32)
	if e.ConfigureWriterGates(testGates, ca) == nil {
		t.Fatal("wrong server accepted")
	}
}

func writerListeners(t *testing.T, e *Edge) (*[3]atomic.Bool, string) {
	t.Helper()
	bundle, ca := writerFixture(t, e)
	if e.ConfigureWriterGates(testGates, ca) != nil {
		t.Fatal("configuration refused")
	}
	var active [3]atomic.Bool
	for i, b := range bundle {
		if i == 2 {
			b = bundle[0]
		} // C presents a different seat's authentic identity.
		pair, err := tls.X509KeyPair(b["pg-server.crt"], b["pg-server.key"])
		if err != nil {
			t.Fatal(err)
		}
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		e.writer.gates[i] = l.Addr().(*net.TCPAddr).AddrPort()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					c.SetDeadline(time.Now().Add(4 * time.Second))
					var v [8]byte
					if _, err := io.ReadFull(c, v[:]); err != nil || v != ([8]byte{0, 0, 0, 8, 4, 210, 22, 47}) || !active[i].Load() {
						return
					}
					if _, err := c.Write([]byte{'S'}); err != nil {
						return
					}
					server := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{pair}})
					if server.Handshake() == nil {
						io.Copy(io.Discard, server)
					}
				}()
			}
		}()
	}
	return &active, ca
}

func TestLiveWriterProbe(t *testing.T) {
	e := testEdge(t)
	active, _ := writerListeners(t, e)
	ctx := t.Context()
	if e.writer.sample(ctx) != nil {
		t.Fatal("no eligible seat")
	}
	active[1].Store(true)
	s := e.writer.sample(ctx)
	if s == nil || s.seat != "B" {
		t.Fatal("did not select B")
	}
	s.conn.Close()
	active[0].Store(true)
	if e.writer.sample(ctx) != nil {
		t.Fatal("multiple writers")
	}
	active[0].Store(false)
	active[2].Store(true)
	if e.writer.sample(ctx) != nil {
		t.Fatal("wrong seat TLS accepted")
	}
	// Losing the unreachable old host must not veto a valid replacement.
	active[2].Store(false)
	e.writer.gates[0] = netip.MustParseAddrPort("127.0.0.1:0")
	s = e.writer.sample(ctx)
	if s == nil || s.seat != "B" {
		t.Fatal("unreachable former leader blocked failover")
	}
	s.conn.Close()
	// Exercise the same autonomous monitor and request path used by both
	// independently deployed Edge processes.
	for _, seat := range []string{"A", "C"} {
		e.routes[seat] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	}
	life, cancel := context.WithCancel(ctx)
	defer cancel()
	e.StartHealth(life)
	waitStatus := func(want int) {
		t.Helper()
		end := time.Now().Add(4 * time.Second)
		for edgeRequest(e, ctx, "/readyz").Code != want {
			if time.Now().After(end) {
				t.Fatalf("expected status %d", want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitStatus(200)
	if edgeRequest(e, ctx, "/rest/v1/").Code != 204 {
		t.Fatal("writer confirmed but API unavailable")
	}
	active[1].Store(false)
	waitStatus(503)
	if edgeRequest(e, ctx, "/storage/v1/test").Code != 503 {
		t.Fatal("writer lost but API admitted")
	}
}

func TestWriterPermitRevokesQueueAndInflight(t *testing.T) {
	e := testEdge(t)
	e.writer = &writerMonitor{}
	e.limits = Limits{MaxInflight: 1, MaxQueue: 1, QueueTimeout: 3 * time.Second}
	ctx := t.Context()
	e.refresh(ctx)
	ready := func(want int) {
		t.Helper()
		if got := edgeRequest(e, ctx, "/readyz").Code; got != want {
			t.Fatalf("readiness %d want %d", got, want)
		}
	}
	feed := func(seat string, ttl time.Duration) net.Conn {
		a, b := net.Pipe()
		t.Cleanup(func() { b.Close() })
		e.updateWriter(ctx, &writerSample{seat, a, time.Now().Add(ttl)})
		return b
	}
	ready(503)
	feed("B", time.Second)
	ready(503)
	feed("B", time.Second)
	ready(503)
	e.refresh(ctx)
	ready(200)
	entered := make(chan struct{}, 2)
	for _, seat := range []string{"A", "C"} {
		e.routes[seat] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-r.Context().Done()
			w.WriteHeader(503)
		})
	}
	done := make(chan int, 2)
	go func() { done <- edgeRequest(e, ctx, "/storage/v1/write").Code }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler never started")
	}
	go func() { done <- edgeRequest(e, ctx, "/functions/v1/work").Code }()
	waitQueue(t, e, 1, "")
	feed("B", time.Second)
	waitQueue(t, e, 1, "")
	feed("A", time.Second)
	ready(503)
	for range 2 {
		select {
		case status := <-done:
			if status != 503 {
				t.Fatal(status)
			}
		case <-time.After(time.Second):
			t.Fatal("stale work still active")
		}
	}
	if len(entered) != 0 {
		t.Fatal("queued request replayed under new seat")
	}
	current := feed("A", time.Second)
	recoverHealth := func() {
		t.Helper()
		ready(503)
		e.refresh(ctx)
		ready(503)
		e.refresh(ctx)
		ready(200)
	}
	recoverHealth()
	current.Close()
	waitLost := func() {
		t.Helper()
		until := time.Now().Add(time.Second)
		for edgeRequest(e, ctx, "/readyz").Code != 503 {
			if time.Now().After(until) {
				t.Fatal("continued to serve after lease loss")
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitLost()
	feed("A", time.Second)
	feed("A", 50*time.Millisecond)
	recoverHealth()
	waitLost()
	feed("B", time.Second)
	feed("B", time.Second)
	recoverHealth()
	e.probe = func(context.Context, string) bool { return false }
	e.refresh(ctx)
	ready(503)
	e.mu.Lock()
	stillValid := e.writerReady(time.Now())
	e.mu.Unlock()
	if !stillValid {
		t.Fatal("API outage invalidated writer")
	}
	e.updateWriter(ctx, nil)
}
