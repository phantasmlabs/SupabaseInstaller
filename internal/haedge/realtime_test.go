package haedge

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testAnon(role string) string {
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"role":"`+role+`"}`)) + ".ZmFrZQ"
}

func TestRealtimeEnrollmentAndPermit(t *testing.T) {
	e := testEdge(t)
	key := testAnon("anon")
	if e.ConfigureRealtime("") != nil || e.ConfigureRealtime(key) == nil || edgeRequest(e, t.Context(), "/readyz/realtime").Code != 404 {
		t.Fatal("accepted without writer gates")
	}
	_, ca := writerFixture(t, e)
	if e.ConfigureWriterGates(testGates, ca) != nil || e.ConfigureRealtime(testAnon("service_role")) == nil || e.ConfigureRealtime(key) != nil {
		t.Fatal("invalid enrollment")
	}
	ctx := t.Context()
	setWriter := func(seat string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.writer.cancel != nil {
			e.writer.cancel()
		}
		e.writer.permit, e.writer.cancel = context.WithCancel(ctx)
		e.writer.current = &writerSample{seat: seat, until: time.Now().Add(time.Minute)}
	}
	setWriter("A")
	healthy := true
	var probes []string
	e.realtime.transport = probeTransport(func(r *http.Request) (*http.Response, error) {
		if r.Host != realtimeHost || r.URL.Path != "/api/tenants/realtime-dev/health" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Fatal("incorrect probe")
		}
		probes = append(probes, r.URL.Host)
		status := 200
		if !healthy {
			status = 503
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})
	ready := func(want int) {
		t.Helper()
		if got := edgeRequest(e, ctx, "/readyz/realtime").Code; got != want {
			t.Fatalf("ready=%d want %d", got, want)
		}
	}
	ready(503)
	e.refreshRealtime(ctx)
	ready(503)
	e.refreshRealtime(ctx)
	ready(200)
	original := e.realtime.session
	healthy = false
	e.refreshRealtime(ctx)
	ready(503)
	if original.Err() == nil || e.writer.permit.Err() != nil {
		t.Fatal("tenant failure must revoke Realtime only")
	}
	healthy = true
	e.refreshRealtime(ctx)
	ready(503)
	e.refreshRealtime(ctx)
	ready(200)
	original = e.realtime.session
	setWriter("B")
	ready(503)
	if original.Err() == nil {
		t.Fatal("writer changed without disconnect")
	}
	e.refreshRealtime(ctx)
	ready(503)
	e.refreshRealtime(ctx)
	ready(200)
	if probes[0] != "managed-realtime-a:4000" || probes[len(probes)-1] != "managed-realtime-b:4000" {
		t.Fatal(probes)
	}
	if edgeRequest(e, ctx, "/realtime/v1/api/tenants").Code != 404 {
		t.Fatal("tenant API exposed")
	}
	for _, q := range []string{"", "?apikey=other", "?apikey=" + key + "&apikey=other"} {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("POST", "/realtime/v1/api/broadcast"+q, nil))
		if w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	e.realtime.transport = probeTransport(func(r *http.Request) (*http.Response, error) {
		if r.Host != realtimeHost || r.URL.Host != "managed-realtime-b:4000" || r.URL.Path != "/api/broadcast" || r.Header.Get("Authorization") != "Bearer user" {
			t.Fatal("wrong broadcast route")
		}
		return &http.Response{StatusCode: 202, Header: make(http.Header), Body: http.NoBody}, nil
	})
	req := httptest.NewRequest("POST", "/realtime/v1/api/broadcast", nil)
	req.Header.Set("apikey", key)
	req.Header.Set("Authorization", "Bearer user")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	if w.Code != 202 {
		t.Fatal(w.Code)
	}
}

func TestRealtimeWebSocketDisconnect(t *testing.T) {
	e := testEdge(t)
	ctx := t.Context()
	active, _ := writerListeners(t, e)
	key := testAnon("anon")
	if e.ConfigureRealtime(key) != nil {
		t.Fatal("realtime config")
	}
	e.limits.MaxInflight = 1
	active[1].Store(true)
	defer e.updateWriter(ctx, nil)
	e.updateWriter(ctx, e.writer.sample(ctx))
	e.updateWriter(ctx, e.writer.sample(ctx))
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != realtimeHost {
			t.Error("untrusted host")
			w.WriteHeader(400)
			return
		}
		if r.URL.Path == "/api/tenants/realtime-dev/health" {
			w.WriteHeader(200)
			return
		}
		if r.URL.Path != "/socket/websocket" || r.URL.Query().Get("apikey") != key || r.URL.Query().Get("vsn") != "1.0.0" || r.Header.Get("Authorization") != "Bearer user" {
			t.Error("websocket rewrite")
			w.WriteHeader(400)
			return
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		fmt.Fprint(buf, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		buf.Flush()
		io.Copy(conn, conn)
	}))
	defer backend.Close()
	e.realtime.transport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "managed-realtime-b:4000" {
			t.Error("did not target writer")
		}
		return new(net.Dialer).DialContext(ctx, "tcp", backend.Listener.Addr().String())
	}
	e.refreshRealtime(ctx)
	e.refreshRealtime(ctx)
	proxy := httptest.NewServer(e)
	defer proxy.Close()
	c, err := net.DialTimeout("tcp", proxy.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(c, "GET /realtime/v1/websocket?vsn=1.0.0&apikey=%s HTTP/1.1\r\nHost: test.invalid\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nAuthorization: Bearer user\r\n\r\n", key)
	reader := bufio.NewReader(c)
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != 101 {
		t.Fatal(err, response)
	}
	fmt.Fprintln(c, "ping")
	if msg, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(msg) != "ping" {
		t.Fatal("tunnel unavailable", err)
	}
	if _, _, status := e.admitRealtime(false); status != 429 {
		t.Fatal("bypassed capacity")
	}
	if err := e.UpdateAdmission(Limits{MaxPerSeat: 1, MaxInflight: 3}); err != nil {
		t.Fatal(err)
	}
	if _, _, status := e.admitRealtime(false); status != 429 {
		t.Fatal("per-seat cap lost the existing WebSocket")
	}
	fmt.Fprintln(c, "after-update")
	if msg, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(msg) != "after-update" {
		t.Fatal("admission reload interrupted the subscription", err)
	}
	e.updateWriter(ctx, nil)
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatal("expected disconnect on permit loss", err)
	}
}
