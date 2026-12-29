package social

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWeChatFlow(t *testing.T) {
	t.Run("dedicated", func(t *testing.T) { testWeChatFlow(t, false) })
	t.Run("project", func(t *testing.T) { testWeChatFlow(t, true) })
}
func testWeChatFlow(t *testing.T, project bool) {
	cfg := Config{Provider: "wechat", AppID: "wx12345678", AppSecret: "wechat-secret", ClientID: "client", ClientSecret: "internal-secret", Generation: "v1", Base: "https://login.example.com/wechat/p", Redirect: "https://p.example.com/auth/v1/callback", Enabled: true}
	if project {
		cfg.Base = "https://p.example.com/oauth/v1/wechat"
		cfg.ProjectID = "p"
	}
	g := New(func(_ context.Context, id, provider string) (Config, error) {
		copy := cfg
		if project {
			if id != DomainKey+"p.example.com" {
				copy.ProjectID = "other"
				copy.Base = "https://other.example.com/oauth/v1/wechat"
			}
		} else if id != "p" {
			copy.ClientID = id
		}
		return copy, nil
	}, fakeGrants{})
	calls := 0
	g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path == "/sns/userinfo" {
			if r.Method != "GET" || r.URL.Host != "api.weixin.qq.com" || r.URL.Query().Get("access_token") != "private-token" || r.URL.Query().Get("openid") != "alice" || r.URL.Query().Has("secret") {
				t.Fatal("bad profile request")
			}
			return mockJSON(`{"openid":"alice","nickname":"小爱","headimgurl":"https://wx.qlogo.cn/face","unionid":"different","email":"private@example.com"}`), nil
		}
		if r.URL.Host != "api.weixin.qq.com" || r.URL.Query().Get("code") != "from-wechat" || r.URL.Query().Get("secret") != cfg.AppSecret {
			t.Fatal("bad exchange")
		}
		return mockJSON(`{"access_token":"private-token","openid":"alice","unionid":"different"}`), nil
	})
	peer := New(g.lookup, g.grants)
	peer.client.Transport = g.client.Transport
	h := g.Handler()
	send := func(method, path, body, auth string, status int) *httptest.ResponseRecorder {
		t.Helper()
		if project {
			path = strings.Replace(path, "/wechat/p/", cfg.Base+"/", 1)
			path = strings.Replace(path, "/wechat/other/", "https://other.example.com/oauth/v1/wechat/", 1)
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if method == "POST" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.SetBasicAuth("client", auth)
		} else if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		if strings.HasSuffix(r.URL.Path, "/callback") || strings.HasSuffix(r.URL.Path, "/userinfo") {
			peer.Handler().ServeHTTP(w, r)
		} else {
			h.ServeHTTP(w, r)
		}
		if w.Code != status {
			t.Fatalf("%s: got %d, expected %d", r.URL.Path, w.Code, status)
		}
		for _, s := range []string{cfg.AppSecret, cfg.ClientSecret, "private-token"} {
			if strings.Contains(w.Body.String()+w.Header().Get("Location"), s) {
				t.Fatal("credential leaked")
			}
		}
		return w
	}
	redirect := func(path string) *url.URL {
		w := send("GET", path, "", "", 302)
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	start := "/wechat/p/authorize?state=original&client_id=client&response_type=code&redirect_uri="
	send("GET", start+"https://wrong.example", "", "", 400)
	start += url.QueryEscape(cfg.Redirect)
	qr := redirect(start)
	nonce := qr.Query().Get("state")
	if qr.Host != "open.weixin.qq.com" || qr.Query().Get("redirect_uri") != cfg.Base+"/callback" || nonce == "" || nonce == "original" {
		t.Fatal("bad QR redirect")
	}
	cb := "/wechat/p/callback?code=from-wechat&state=" + nonce
	send("GET", strings.Replace(cb, "/p/", "/other/", 1), "", "", 400)
	back := redirect(cb)
	if !strings.HasPrefix(back.String(), cfg.Redirect+"?") || back.Query().Get("state") != "original" || back.Query().Get("code") == "" {
		t.Fatal("bad callback")
	}
	send("GET", cb, "", "", 400)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {cfg.Redirect}}.Encode()
	send("POST", "/wechat/p/token", form, "bad", 401)
	token := send("POST", "/wechat/p/token", form, cfg.ClientSecret, 200)
	send("POST", "/wechat/p/token", form, cfg.ClientSecret, 400)
	var result map[string]any
	if err := json.Unmarshal(token.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	bearer := result["access_token"].(string)
	info := send("GET", "/wechat/p/userinfo", "", bearer, 200)
	var claims map[string]string
	if err := json.Unmarshal(info.Body.Bytes(), &claims); err != nil || claims["sub"] != "wx12345678:alice" || claims["avatar_url"] != "https://wx.qlogo.cn/face" || claims["name"] != "小爱" || len(claims) != 7 {
		t.Fatal(info.Body.String())
	}
	send("GET", "/wechat/p/userinfo", "", bearer, 401)
	denied := redirect("/wechat/p/callback?state=" + redirect(start).Query().Get("state"))
	if denied.Query().Get("error") != "access_denied" || calls != 2 {
		t.Fatal("denial did not fail closed")
	}
	expired, _ := g.grants.Issue(context.Background(), grantScope("p", cfg, "/callback"), "original", -time.Second)
	send("GET", "/wechat/p/callback?state="+expired, "", "", 400)
	cfg.Enabled = false
	send("GET", start, "", "", 404)
	send("GET", "/api/projects", "", "", 404)
}

type fakeGrants map[string]struct {
	value string
	until time.Time
}

func (g fakeGrants) Ready(context.Context) bool { return true }
func (g fakeGrants) Issue(_ context.Context, scope, value string, ttl time.Duration) (string, error) {
	key := rand.Text()
	g[scope+key] = struct {
		value string
		until time.Time
	}{value, time.Now().Add(ttl)}
	return key, nil
}
func (g fakeGrants) Take(_ context.Context, scope, key string) (string, error) {
	v := g[scope+key]
	delete(g, scope+key)
	if time.Now().After(v.until) {
		return "", nil
	}
	return v.value, nil
}
