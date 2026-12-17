package social

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func bridgeIdentities(t *testing.T) (string, string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "private test CA"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	root, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(name string, serial int64) string {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), DNSNames: []string{name},
			NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		if name == "social-bridge" {
			cert.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
			cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}
		raw, err := x509.CreateCertificate(rand.Reader, cert, ca, pub, priv)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		write := func(path, kind string, data []byte) {
			if err := os.WriteFile(filepath.Join(dir, path), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600); err != nil {
				t.Fatal(err)
			}
		}
		write("ca.crt", "CERTIFICATE", root)
		write("tls.crt", "CERTIFICATE", raw)
		write("tls.key", "PRIVATE KEY", keyDER)
		return dir
	}
	return issue("social-bridge", 2), issue("oauth-gateway", 3), issue("another-service", 4)
}

func TestRemoteBridgeFailover(t *testing.T) {
	server, client, other := bridgeIdentities(t)
	l, err := ListenRemote("127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Provider: "wechat", Base: "https://login.example.test/wechat/ha.k3s-project",
		Redirect: "https://api.example.test/auth/v1/callback", Generation: "1", ClientID: "client", Enabled: true}
	lookup := func(context.Context, string, string) (Config, error) { return cfg, nil }
	events := make(chan AuditEvent, 3)
	record := func(_ context.Context, e AuditEvent) error { events <- e; return nil }
	srv := http.Server{Handler: CallbackHandler(AuditHandler(ConfigHandler(lookup, fakeGrants{}), record), lookup,
		func(context.Context, string, Config) bool { return true })}
	go srv.Serve(l)
	defer srv.Close()
	origin := "https://" + l.Addr().String()
	bridge := func(dir string) *Bridge {
		b, e := NewRemoteBridge(origin, dir)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(b.client.CloseIdleConnections)
		return b
	}
	for _, v := range []string{"http://manager", "https://admin@manager", "https://manager/path", "https://manager?redirect"} {
		if _, err := NewRemoteBridge(v, client); err == nil {
			t.Fatal("invalid private destination accepted")
		}
	}
	if bridge(other).Ready(t.Context()) {
		t.Fatal("wrong client SAN accepted")
	}
	first, second := bridge(client), bridge(client)
	if !first.Ready(t.Context()) || !second.Ready(t.Context()) || !second.waitForProbes(t.Context(), "ha.k3s-project", cfg, 0) {
		t.Fatal("bridge not ready")
	}
	get := func(b *Bridge, path string, want int) *url.URL {
		r := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		b.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status %d want %d", w.Code, want)
		}
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	nonce := get(first, "/wechat/ha.k3s-project/authorize?state=from-auth&response_type=code&client_id=client&redirect_uri="+url.QueryEscape(cfg.Redirect), 302).Query().Get("state")
	first.client.CloseIdleConnections()
	path := "/wechat/ha.k3s-project/callback?error=access_denied&state=" + nonce
	back := get(second, path, 302)
	if back.Query().Get("state") != "from-auth" || back.Query().Get("error") != "access_denied" {
		t.Fatal("lost pending request")
	}
	get(bridge(client), path, 400)
	if len(events) != 2 || (<-events).Result != "denied" || (<-events).Result != "rejected" {
		t.Fatal("audit not recorded")
	}
	for _, stage := range []string{"/token", "/userinfo"} {
		scope := grantScope("ha.k3s-project", cfg, stage)
		key, err := first.Issue(t.Context(), scope, "uid", time.Minute)
		if err != nil || key == "" {
			t.Fatal("issue failed")
		}
		if v, err := second.Take(t.Context(), scope, key); err != nil || v != "uid" {
			t.Fatal("consume failed")
		}
		if v, err := first.Take(t.Context(), scope, key); err != nil || v != "" {
			t.Fatal("grant replayed")
		}
	}
	srv.Close()
	if second.Ready(t.Context()) {
		t.Fatal("reported healthy after bridge failure")
	}
	if _, err := second.Issue(t.Context(), grantScope("ha.k3s-project", cfg, "/token"), "uid", time.Minute); err == nil {
		t.Fatal("local fallback accepted")
	}
}
