package haedge

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEdgeDrain(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "edge-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	id := strings.Repeat("a", 32)
	e, err := New(dir, id, "AC")
	if err != nil {
		t.Fatal(err)
	}
	e.probe = func(context.Context, string) bool { return true }
	ln, err := net.Listen("unix", filepath.Join(dir, id+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go e.ServeControl(c)
		}
	}()
	s, err := Open(t.Context(), dir, id, "AC")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Open(t.Context(), dir, id, "AC"); err == nil {
		t.Fatal("second controller")
	}
	e.refresh(t.Context())
	entered, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e.routes["A"] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/v1/slow" {
			close(entered)
			<-finish
		}
		w.Write([]byte("A"))
	})
	e.routes["C"] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("C")) })
	call := func(path string) string {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Body.String()
	}
	go func() { defer close(done); call("/rest/v1/slow") }()
	<-entered
	result := make(chan error, 1)
	go func() { result <- s.Hold("A") }()
	deadline := time.Now().Add(time.Second)
	for {
		e.mu.Lock()
		held := e.held
		e.mu.Unlock()
		if held == "A" {
			break
		}
		if time.Now().After(deadline) {
			close(finish)
			t.Fatal("not held")
		}
		time.Sleep(time.Millisecond)
	}
	if call("/functions/v1/test") != "C" || call("/rest/v1/") != "C" {
		t.Error("new traffic on draining seat")
	}
	select {
	case <-result:
		close(finish)
		t.Fatal("early receipt")
	default:
	}
	close(finish)
	<-done
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	restored, err := New(dir, id, "AC")
	if err != nil || restored.held != "A" {
		t.Fatal("lost drain", err)
	}
	if err = s.Release("A"); err != nil {
		t.Fatal(err)
	}
	if call("/rest/v1/")+call("/rest/v1/") != "AC" {
		t.Fatal("missing release")
	}
	if e.change(context.Background(), "hold", "B") == nil {
		t.Fatal("unknown seat")
	}
}

func TestEdgeHTTPForwarding(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	e, err := New(dir, strings.Repeat("c", 32), "ABC")
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/v1/" || r.URL.Path == "/functions/v1/health" {
			w.WriteHeader(200)
			return
		}
		if r.Header.Get("Authorization") != "Bearer local-test" || r.URL.RequestURI() != "/rest/v1/items?select=id" || r.Header.Get("X-Forwarded-For") == "forged" {
			t.Error("incorrect forwarding")
		}
		w.Write([]byte(r.Host))
	}))
	defer backend.Close()
	for _, route := range e.routes {
		transport := route.(*httputil.ReverseProxy).Transport.(*http.Transport)
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, backend.Listener.Addr().String())
		}
	}
	e.refresh(t.Context())
	upstream := httptest.NewServer(e)
	defer upstream.Close()
	for i, seat := range []string{"a", "c", "a", "c", "a", "b"} {
		req, _ := http.NewRequest("GET", upstream.URL+"/rest/v1/items?select=id", nil)
		req.Header.Set("Authorization", "Bearer local-test")
		req.Header.Set("X-Forwarded-For", "forged")
		resp, err := upstream.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || string(raw) != "managed-gateway-"+seat+":8080" {
			t.Fatalf("seat %s: %q %v", seat, raw, err)
		}
		if i == 0 {
			if err = e.change(t.Context(), "hold", "B"); err != nil {
				t.Fatal(err)
			}
		}
		if i == 3 {
			if err = e.change(t.Context(), "release", "B"); err != nil {
				t.Fatal(err)
			}
		}
	}
}
