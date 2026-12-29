package haedge

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testEdge(t *testing.T) *Edge {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "edge-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	e, err := New(dir, strings.Repeat("a", 32), "AC")
	if err != nil {
		t.Fatal(err)
	}
	e.probe = func(context.Context, string) bool { return true }
	return e
}

func TestEdgeHealth(t *testing.T) {
	e := testEdge(t)
	down := ""
	e.probe = func(_ context.Context, s string) bool { return !strings.Contains(down, s) }
	for _, s := range []string{"A", "C"} {
		e.routes[s] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(s)) })
	}
	check := func(path string, want int, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want || w.Body.String() != body {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body.String())
		}
	}
	ctx := t.Context()
	check("/readyz", 503, "")
	e.refresh(ctx)
	check("/readyz", 200, "")
	check("/rest/v1/", 200, "A")
	down = "C"
	e.refresh(ctx)
	check("/rest/v1/", 200, "A")
	if e.change(ctx, "hold", "A") == nil {
		t.Fatal("isolated only healthy seat")
	}
	down = "AC"
	e.refresh(ctx)
	check("/readyz", 503, "")
	check("/functions/v1/health", 503, "")
	down = ""
	e.refresh(ctx)
	check("/readyz", 503, "")
	e.refresh(ctx)
	check("/readyz", 200, "")
	if e.change(ctx, "hold", "C") != nil {
		t.Fatal("drain")
	}
	e.refresh(ctx)
	check("/rest/v1/", 200, "A")
	down = "A"
	e.refresh(ctx)
	check("/readyz", 503, "")
	down = ""
	e.refresh(ctx)
	e.refresh(ctx)
	check("/rest/v1/", 200, "A")
	e.health["A"] = healthSample{successes: 2, checked: time.Now().Add(-healthLifetime)}
	check("/readyz", 503, "")
}

func TestPairedControllers(t *testing.T) {
	a, b := testEdge(t), testEdge(t)
	ctx := t.Context()
	for _, e := range []*Edge{a, b} {
		ln, err := net.Listen("unix", filepath.Join(e.dir, e.server+".sock"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go e.ServeControl(c)
			}
		}()
	}
	if !Configured(a.dir, b.dir, a.server) || Configured(a.dir, b.dir+"/missing", a.server) {
		t.Fatal("socket detection")
	}
	if a.change(ctx, "hold", "C") != nil {
		t.Fatal("partial hold")
	}
	open := func() *Group {
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			g, err := OpenGroup(ctx, a.dir, b.dir, a.server, "AC")
			if err == nil {
				return g
			}
			time.Sleep(time.Millisecond * 10)
		}
		t.Fatal("cannot open pair")
		return nil
	}
	g := open()
	if g.Held() != "C" || g.Hold("C") != nil || g.members[1].Held() != "C" {
		t.Fatal("did not reconcile partial drain")
	}
	if g.Release("C") != nil || g.Held() != "" {
		t.Fatal("failed release")
	}
	if err := g.members[1].c.Close(); err != nil {
		t.Fatal(err)
	}
	if g.Hold("A") == nil {
		t.Fatal("accepted missing peer")
	}
	g.Close()
	g = open()
	defer g.Close()
	if g.Held() != "A" || g.Hold("A") != nil || g.Release("A") != nil {
		t.Fatal("failed recovery")
	}
}
