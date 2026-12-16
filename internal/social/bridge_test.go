package social

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestGatewayBridge(t *testing.T) {
	// Keep socket names below the Unix path limit on macOS.
	dir, err := os.MkdirTemp("/tmp", "social-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.sock")
	l, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: ConfigHandler(func(ctx context.Context, id, provider string) (Config, error) {
		return Config{Provider: provider, Enabled: id == "live", Generation: "rev", AppSecret: "private"}, nil
	}, fakeGrants{})}
	go srv.Serve(l)
	defer srv.Close()
	bridge := NewBridge(path)
	cfg, err := bridge.Lookup(context.Background(), "live", "wechat")
	if err != nil || cfg.AppSecret != "private" {
		t.Fatal("private lookup failed", err)
	}
	for _, id := range []string{"disabled", "..", "x/y"} {
		if _, err = bridge.Lookup(context.Background(), id, "wechat"); err == nil {
			t.Fatal("unexpected config")
		}
	}
	public := bridge.Handler()
	check := func(path string, status int) {
		w := httptest.NewRecorder()
		public.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status {
			t.Fatal(path, w.Code)
		}
	}
	check("/config/wechat/live", 404)
	check("/health/ready", 204)
	srv.Close()
	check("/health/ready", 503)
	check("/health/live", 204)
}

func TestAuditPrivateAndScoped(t *testing.T) {
	events := make(chan AuditEvent, 1)
	internal := httptest.NewServer(AuditHandler(http.NotFoundHandler(), func(_ context.Context, e AuditEvent) error { events <- e; return nil }))
	defer internal.Close()
	bridge := &Bridge{client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/config/wechat/bee" {
			w := httptest.NewRecorder()
			respond(w, 200, Config{Provider: "wechat", Enabled: true, Generation: "rev"})
			return w.Result(), nil
		}
		return http.Post(internal.URL+r.URL.Path, "application/json", r.Body)
	})}}
	public := bridge.Handler()
	w := httptest.NewRecorder()
	public.ServeHTTP(w, httptest.NewRequest("POST", "/audit", nil))
	if w.Code != 404 {
		t.Fatal("public audit route")
	}
	w = httptest.NewRecorder()
	public.ServeHTTP(w, httptest.NewRequest("GET", "/wechat/bee/userinfo", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	select {
	case event := <-events:
		if event.Project != "bee" || event.Result != "rejected" || event.Stage != "/userinfo" || event.Provider != "wechat" {
			t.Fatal(event)
		}
	default:
		t.Fatal("missing event")
	}
}
