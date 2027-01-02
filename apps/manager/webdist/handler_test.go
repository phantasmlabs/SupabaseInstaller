package webdist

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func TestSPAHandlerFallsBackOnlyForWebRoutes(t *testing.T) {
	assets := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("web app")},
		"assets/app.js": &fstest.MapFile{Data: []byte("javascript")},
	}
	handler := NewHandler(fs.FS(assets))

	for _, path := range []string{"/", "/index.html", "/projects/bee/overview"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: expected fresh app shell", path)
		}
		if response.Code != http.StatusOK || response.Body.String() != "web app" {
			t.Fatalf("%s: status = %d, body = %q", path, response.Code, response.Body.String())
		}
	}
	for _, path := range []string{"/api/missing", "/health/missing"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, response.Code)
		}
	}
}

func FuzzAssetCacheBoundary(f *testing.F) {
	for _, p := range []string{"/assets/app-12345678.js", "/assets/app-12345678.css", "/assets/app-12345678.woff2", "/assets/missing-12345678.js", "/assets/app.js", "/assets/../index.html", "/api/session", "/login", "/health", "/assets/app-12345678.js/"} {
		f.Add(p)
	}
	assets := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("shell")}, "assets/app.js": &fstest.MapFile{Data: []byte("unversioned")}}
	for _, ext := range []string{"js", "css", "woff2"} {
		assets["assets/app-12345678."+ext] = &fstest.MapFile{Data: []byte("static")}
	}
	handler := NewHandler(assets)
	f.Fuzz(func(t *testing.T, p string) {
		if len(p) > 512 || len(p) == 0 || p[0] != '/' {
			return
		}
		r := httptest.NewRequest("GET", "/", nil)
		r.URL.Path = p
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		want := p == "/assets/app-12345678.js" || p == "/assets/app-12345678.css" || p == "/assets/app-12345678.woff2"
		if (w.Header().Get("Cache-Control") == "public, max-age=31536000, immutable") != want || (want && (w.Code != 200 || w.Body.String() != "static")) {
			t.Fatalf("%q: %d %s", p, w.Code, w.Header().Get("Cache-Control"))
		}
		if p == "/assets/missing-12345678.js" && w.Code != 404 {
			t.Error("missing asset returned app shell")
		}
	})
}

func TestWorkspacePreloadIsStaticAndRouteScoped(t *testing.T) {
	const bundle = "assets/workspace-abc_123-.js"
	assets := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("app")}, bundle: &fstest.MapFile{Data: []byte("workspace")}}
	h := NewHandler(assets)
	for _, p := range []string{"/projects", "/projects/example/overview", "/projects/example/functions", "/settings", "/nodes", "/", "/setup", "/login", "/api/session", "/health/ready", "/" + bundle, "/projects-unrelated"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		want := ""
		switch p {
		case "/projects", "/projects/example/overview", "/projects/example/functions", "/settings", "/nodes":
			want = "</" + bundle + ">; rel=modulepreload; crossorigin"
		}
		if got := w.Header().Get("Link"); got != want {
			t.Fatalf("%s: got %q, want %q", p, got, want)
		}
	}
	assets["assets/workspace-12345678.js"] = &fstest.MapFile{}
	w := httptest.NewRecorder()
	NewHandler(assets).ServeHTTP(w, httptest.NewRequest("GET", "/projects", nil))
	if w.Header().Get("Link") != "" {
		t.Fatal("ambiguous deployment guessed a bundle")
	}
}
