package social

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func mockJSON(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func TestSocialIdentifiers(t *testing.T) {
	for _, tc := range []struct{ provider, host, body, id string }{
		{"weibo", "api.weibo.com", `{"access_token":"t","uid":9007199254740993}`, "9007199254740993"},
		{"taobao", "oauth.taobao.com", `{"access_token":"t","taobao_user_id":"1234"}`, "1234"},
		{"taobao", "oauth.taobao.com", `{"access_token":"t","taobao_user_nick":"nick"}`, ""},
		{"weibo", "api.weibo.com", `{"error":"denied","uid":"123"}`, ""},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			c := Config{Provider: tc.provider, AppID: "123456", AppSecret: "private", Base: "https://login.example.com/" + tc.provider + "/bee"}
			u, err := url.Parse(c.authorize("nonce"))
			if !c.Valid() || err != nil || u.Host != tc.host || u.Query().Get("state") != "nonce" || u.Query().Get("redirect_uri") != c.Base+"/callback" {
				t.Fatal("wrong authorization request")
			}
			g := New(nil, nil)
			g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != "POST" || r.URL.Host != tc.host || r.PostFormValue("client_secret") != "private" || r.PostFormValue("redirect_uri") != c.Base+"/callback" {
					t.Fatal("wrong token request")
				}
				return mockJSON(tc.body), nil
			})
			want := ""
			if tc.id != "" {
				want = c.AppID + ":" + tc.id
			}
			if got := g.exchange(context.Background(), c, "code"); got != want {
				t.Fatalf("identity %q, want %q", got, want)
			}
		})
	}
}

func TestAlipaySignedExchange(t *testing.T) {
	app, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKIXPublicKey(&platform.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding
	c := Config{Provider: "alipay", AppID: "1234567890123456", AppSecret: b64.EncodeToString(x509.MarshalPKCS1PrivateKey(app)), PublicKey: b64.EncodeToString(key), Base: "https://login.example.com/alipay/bee"}
	if !c.Valid() {
		t.Fatal("keys rejected")
	}
	g := New(nil, nil)
	tamper := false
	g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		signature, err := b64.DecodeString(r.PostForm.Get("sign"))
		digest := signingDigest(r.PostForm)
		if err != nil || r.URL.Host != "openapi.alipay.com" || r.PostForm.Get("code") != "code" || rsa.VerifyPKCS1v15(&app.PublicKey, crypto.SHA256, digest[:], signature) != nil {
			t.Fatal("bad request signature")
		}
		body := `{"access_token":"platform-secret","open_id":"alice"}`
		hash := sha256.Sum256([]byte(body))
		sig, err := rsa.SignPKCS1v15(rand.Reader, platform, crypto.SHA256, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		if tamper {
			body = strings.Replace(body, "alice", "bob", 1)
		}
		return mockJSON(`{"alipay_system_oauth_token_response":` + body + `,"sign":"` + b64.EncodeToString(sig) + `"}`), nil
	})
	if g.exchange(context.Background(), c, "code") != c.AppID+":alice" {
		t.Fatal("signed response rejected")
	}
	tamper = true
	if g.exchange(context.Background(), c, "code") != "" {
		t.Fatal("tampered response accepted")
	}
}

func TestVideoPlatformLogin(t *testing.T) {
	for _, tc := range []struct{ name, authorize, scope, token, body, invalid string }{
		{"douyin", "https://open.douyin.com/platform/oauth/connect", "user_info", "https://open.douyin.com/oauth/access_token/", `{"data":{"error_code":0,"access_token":"token","open_id":"user"}}`, `{"data":{"error_code":1,"access_token":"token","open_id":"user"}}`},
		{"tiktok", "https://www.tiktok.com/v2/auth/authorize/", "user.info.basic", "https://open.tiktokapis.com/v2/oauth/token/", `{"access_token":"token","open_id":"user"}`, `{"error":"denied","access_token":"token","open_id":"user"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{Provider: tc.name, AppID: "test_client", AppSecret: "private", Base: "https://login.example.test/" + tc.name + "/project"}
			u, err := url.Parse(c.authorize("nonce"))
			if err != nil || !c.Valid() || u.Scheme+"://"+u.Host+u.Path != tc.authorize || u.Query().Get("client_key") != c.AppID || u.Query().Get("scope") != tc.scope || u.Query().Get("state") != "nonce" || u.Query().Get("redirect_uri") != c.Base+"/callback" {
				t.Fatal("authorize")
			}
			g := New(nil, nil)
			for _, test := range []struct{ body, want string }{{tc.body, "test_client:user"}, {tc.invalid, ""}, {"{}", ""}} {
				g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if r.Method != "POST" || r.URL.String() != tc.token || r.PostFormValue("client_secret") != c.AppSecret || r.PostFormValue("code") != "fixture" || r.PostFormValue("client_key") != c.AppID || tc.name == "tiktok" && r.PostFormValue("redirect_uri") != c.Base+"/callback" {
						t.Fatal("token exchange")
					}
					return mockJSON(test.body), nil
				})
				if got := g.exchange(context.Background(), c, "fixture"); got != test.want {
					t.Fatalf("got %q", got)
				}
			}
		})
	}
}
