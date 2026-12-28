package authadmin

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalAdminUnix(t *testing.T) {
	dir, err := os.MkdirTemp("", "auth")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "bee-8000.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/v1/admin/custom-providers/custom:douyin" || r.Header.Get("apikey") != "test" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong request")
		}
		w.WriteHeader(204)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	for _, slug := range []string{"bee", "other", "../bee"} {
		c, err := localAdminClient(dir, slug, 8000)
		if err == nil {
			err = adminRequest(context.Background(), c, "http://localhost/auth/v1", []byte("test"), "GET", "/admin/custom-providers/custom:douyin", nil, nil)
		}
		if (err == nil) != (slug == "bee") {
			t.Fatal(slug, err)
		}
	}
}
