package webdist

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
)

// Assets contains the production React build copied here by the Manager image build.
//
//go:embed all:dist
var embedded embed.FS

func Embedded() fs.FS {
	assets, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err)
	}
	return assets
}

// Vite emits eight-character content hashes. Never cache an SPA fallback
// under a missing chunk URL, even across rolling upgrades.
var versioned = regexp.MustCompile(`^/assets/[A-Za-z0-9_.-]+-[A-Za-z0-9_-]{8}\.(js|css|woff2?)$`)

func NewHandler(assets fs.FS) http.Handler {
	files := http.FileServer(http.FS(assets))
	// Only hint the public, versioned JS for dashboard routes. API calls
	// (notably session/CSRF refresh) must never be browser preloads.
	var workspace string
	if matches, err := fs.Glob(assets, "assets/workspace-????????.js"); err == nil && len(matches) == 1 && versioned.MatchString("/"+matches[0]) {
		workspace = "</" + matches[0] + ">; rel=modulepreload; crossorigin"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		switch strings.SplitN(name, "/", 2)[0] {
		case "api", "health":
			http.NotFound(w, r)
			return
		case "assets":
			info, err := fs.Stat(assets, name)
			if err != nil || !info.Mode().IsRegular() {
				http.NotFound(w, r)
				return
			}
			if versioned.MatchString(r.URL.EscapedPath()) && (r.Method == "GET" || r.Method == "HEAD") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			files.ServeHTTP(w, r)
			return
		}
		if name != "." && name != "index.html" {
			if info, err := fs.Stat(assets, name); err == nil && info.Mode().IsRegular() {
				files.ServeHTTP(w, r)
				return
			}
		}
		contents, err := fs.ReadFile(assets, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if workspace != "" && (name == "projects" || strings.HasPrefix(name, "projects/") || name == "settings" || name == "nodes") {
			w.Header().Add("Link", workspace)
		}
		http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(contents))
	})
}
