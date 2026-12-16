package socialstate

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/social"
)

func TestSharedGrantLedger(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "grants.db")
	key, _ := secrets.NewCipher(bytes.Repeat([]byte{9}, 32))
	now := time.Now()
	open := func() *Store {
		s, err := Open(path, key)
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return now }
		t.Cleanup(func() { s.Close() })
		return s
	}
	a := open()
	token, err := a.Issue(ctx, "project-a", "private-ticket", time.Minute)
	if err != nil || token == "" {
		t.Fatal(err)
	}
	var raw []byte
	if err = a.db.QueryRow("select ciphertext from grants").Scan(&raw); err != nil || bytes.Contains(raw, []byte("private-ticket")) {
		t.Fatal("grant not encrypted")
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	a = open()
	b := open()
	if got, err := b.Take(ctx, "project-b", token); got != "" || err != nil {
		t.Fatal("cross-project grant")
	}
	var wins atomic.Int32
	var group sync.WaitGroup
	for i := 0; i < 32; i++ {
		group.Go(func() {
			got, err := []*Store{a, b}[i%2].Take(ctx, "project-a", token)
			if err != nil {
				t.Error(err)
			}
			if got == "private-ticket" {
				wins.Add(1)
			} else if got != "" {
				t.Error("wrong value")
			}
		})
	}
	group.Wait()
	if wins.Load() != 1 {
		t.Fatalf("consumed %d times", wins.Load())
	}
	token, err = a.Issue(ctx, "project-a", "old", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got, err := b.Take(ctx, "project-a", token); got != "" || err != nil {
		t.Fatal("expired grant accepted")
	}
	if err = b.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err = b.db.QueryRow("select count(*) from grants").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("expired grants retained")
	}
}

func TestGatewayReplicaHandoff(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "grant-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	key, _ := secrets.NewCipher(bytes.Repeat([]byte{5}, 32))
	socket := filepath.Join(dir, "config.sock")
	cfg := social.Config{Enabled: true, Provider: "wechat", ClientID: "client", Generation: "one", Redirect: "https://api.example.test/auth/v1/callback", Base: "https://login.example.test/wechat/sample", AppID: "wx12345678"}
	start := func() func() {
		store, err := Open(filepath.Join(dir, "grants.db"), key)
		if err != nil {
			t.Fatal(err)
		}
		l, err := social.Listen(socket)
		if err != nil {
			t.Fatal(err)
		}
		srv := http.Server{Handler: social.ConfigHandler(func(_ context.Context, id, provider string) (social.Config, error) {
			c := cfg
			c.Base = "https://login.example.test/" + provider + "/" + id
			return c, nil
		}, store)}
		go srv.Serve(l)
		return func() { srv.Close(); store.Close() }
	}
	stop := start()
	a, b := social.NewBridge(socket).Handler(), social.NewBridge(socket).Handler()
	send := func(h http.Handler, path string, status int) *url.URL {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status {
			t.Fatal(w.Code, status)
		}
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	login := "/wechat/sample/authorize?response_type=code&state=original&client_id=client&redirect_uri=" + url.QueryEscape(cfg.Redirect)
	nonce := send(a, login, 302).Query().Get("state")
	if nonce == "" {
		t.Fatal("missing state")
	}
	stop()
	send(b, "/health/ready", 503)
	stop = start()
	defer stop()
	callback := fmt.Sprintf("/wechat/sample/callback?state=%s&error=access_denied", nonce)
	send(b, "/wechat/another/callback?state="+nonce, 400)
	result := send(b, callback, 302)
	if result.Query().Get("state") != "original" || result.Query().Get("error") != "access_denied" {
		t.Fatal("lost state")
	}
	send(a, callback, 400)
}
