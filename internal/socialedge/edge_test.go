package socialedge

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestAdmin(t *testing.T) {
	const host = "admin.example.test"
	const path = "/auth/v1/admin/custom-providers"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("header filtering")
		}
		w.WriteHeader(204)
	}))
	defer backend.Close()
	u, _ := url.Parse(backend.URL)
	h := Admin(host, netip.MustParseAddr("10.0.0.1"), u, "https://login.example.test", "fixture")
	for _, tc := range []struct {
		method, path, ip string
		status           int
	}{
		{"GET", path + "/custom:wechat", "10.0.0.1", 204}, {"POST", path, "10.0.0.1", 400},
		{"GET", path + "/custom:wechat", "10.0.0.2", 403}, {"DELETE", path + "/custom:wechat", "10.0.0.1", 405},
		{"POST", path + "?x=1", "10.0.0.1", 403}, {"GET", path + "/custom:other", "10.0.0.1", 403},
		{"GET", path + "/../users", "10.0.0.1", 403},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Host = host
		r.RemoteAddr = tc.ip + ":123"
		r.TLS = &tls.ConnectionState{ServerName: host}
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("Cookie", "drop")
		r.Header.Set("X-Forwarded-For", "10.0.0.1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s %s: %d", tc.method, tc.path, w.Code)
		}
	}
}
func TestTunnelRejectsOtherDestinations(t *testing.T) {
	h := Tunnel("login.example.test", func(context.Context) (net.Conn, error) { t.Fatal("unexpected dial"); return nil, nil })
	for _, target := range []string{"login.example.test:80", "other.example.test:443", "127.0.0.1:443", "login.example.test.evil:443"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("CONNECT", target, nil))
		if w.Code != 403 {
			t.Fatal(target)
		}
	}
}

func TestRegistrationBinding(t *testing.T) {
	const base = "https://login.example.test/wechat/ha.fixture"
	const body = `{"identifier":"custom:wechat","provider_type":"oauth2","enabled":true,"client_id":"client","client_secret":"test","email_optional":true,"authorization_url":"` + base + `/authorize","token_url":"` + base + `/token","userinfo_url":"` + base + `/userinfo"}`
	for _, data := range []string{body, body + "{}", strings.Replace(body, "wechat", "other", 1), strings.Replace(body, "ha.fixture", "ha.other", 1), strings.Replace(body, "login.example.test", "other.example.test", 1)} {
		r := httptest.NewRequest("POST", "/auth/v1/admin/custom-providers", strings.NewReader(data))
		if registration(r, "https://login.example.test", "fixture") != (data == body) {
			t.Fatal("unexpected registration decision")
		}
	}
}
