package haedge

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestPrivateLoad(t *testing.T) {
	e := testEdge(t)
	if e.loadSnapshot() != nil {
		t.Fatal("unhealthy sample")
	}
	e.refresh(context.Background())
	for _, s := range []string{"A", "C"} {
		e.routes[s] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/rest/v1/a":
				w.Write([]byte("ok"))
			case "/rest/v1/b":
				w.WriteHeader(403)
			default:
				w.WriteHeader(503)
			}
		})
	}
	for _, path := range []string{"/rest/v1/a", "/rest/v1/b", "/functions/v1/echo", "/functions/v1/health"} {
		e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	ln, err := net.Listen("unix", filepath.Join(e.dir, e.server+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			e.ServeControl(c)
		}
	}()
	g, err := OpenGroup(t.Context(), e.dir, "", e.server, e.seats)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	snapshots, err := g.Load()
	if err != nil || len(snapshots) != 1 || snapshots[0].Rest != (ServiceLoad{Success: 1}) || snapshots[0].Functions != (ServiceLoad{Failed: 1}) {
		t.Fatal(snapshots, err)
	}
}
