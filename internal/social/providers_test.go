package social

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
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
			if got := g.exchangeToken(context.Background(), c, "code"); got.id != tc.id {
				t.Fatalf("identity %q, want %q", got.id, tc.id)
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
	tamperProfile := false
	g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		signature, err := b64.DecodeString(r.PostForm.Get("sign"))
		digest := signingDigest(r.PostForm)
		if err != nil || r.URL.Host != "openapi.alipay.com" || rsa.VerifyPKCS1v15(&app.PublicKey, crypto.SHA256, digest[:], signature) != nil {
			t.Fatal("bad request signature")
		}
		field := "alipay_system_oauth_token_response"
		body := `{"access_token":"platform-secret","open_id":"alice","user_id":"old-id"}`
		if r.PostForm.Get("method") == "alipay.user.info.share" {
			if r.PostForm.Get("auth_token") != "platform-secret" || r.PostForm.Has("code") {
				t.Fatal("bad user info authorization")
			}
			field = "alipay_user_info_share_response"
			body = `{"code":"10000","user_id":"old-id","nick_name":"alice","avatar":"https://tfsimg.alipay.com/avatar.jpg"}`
		} else if r.PostForm.Get("code") != "code" {
			t.Fatal("bad exchange")
		}
		hash := sha256.Sum256([]byte(body))
		sig, err := rsa.SignPKCS1v15(rand.Reader, platform, crypto.SHA256, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		if tamper || tamperProfile && field == "alipay_user_info_share_response" {
			body = strings.Replace(body, "alice", "bob", 1)
		}
		return mockJSON(`{"` + field + `":` + body + `,"sign":"` + b64.EncodeToString(sig) + `"}`), nil
	})
	if got := g.exchange(context.Background(), c, "code"); got.Subject != c.AppID+":alice" || got.Name != "alice" || got.Picture == "" {
		t.Fatal("signed response rejected")
	}
	tamperProfile = true
	if got := g.exchange(context.Background(), c, "code"); got.Subject != c.AppID+":alice" || got.profile != (profile{}) {
		t.Fatal("tampered profile accepted or identity lost")
	}
	tamper = true
	if g.exchange(context.Background(), c, "code").Subject != "" {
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
					if r.URL.Path == "/oauth/userinfo/" && test.want != "" && tc.name == "douyin" {
						var body map[string]string
						if r.Method != "POST" || r.URL.String() != "https://open.douyin.com/oauth/userinfo/" || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 2 || body["access_token"] != "token" || body["open_id"] != "user" {
							t.Fatal("wrong Douyin profile request")
						}
						return mockJSON(`{"err_no":0,"data":{"error_code":"0","open_id":"user","nickname":"小明","avatar":"https://cdn.example.test/avatar","client_key":"test_client"}}`), nil
					}
					if r.URL.Path == "/v2/user/info/" && test.want != "" && tc.name == "tiktok" {
						if r.Method != "GET" || r.URL.String() != "https://open.tiktokapis.com/v2/user/info/?fields=open_id,display_name,avatar_url" || r.Header.Get("Authorization") != "Bearer token" {
							t.Fatal("wrong TikTok profile request")
						}
						return mockJSON(`{"error":{"code":"ok"},"data":{"user":{"open_id":"user","display_name":"小明","avatar_url":"https://cdn.example.test/avatar"}}}`), nil
					}
					if r.Method != "POST" || r.URL.String() != tc.token || r.PostFormValue("client_secret") != c.AppSecret || r.PostFormValue("code") != "fixture" || r.PostFormValue("client_key") != c.AppID || tc.name == "tiktok" && r.PostFormValue("redirect_uri") != c.Base+"/callback" {
						t.Fatal("token exchange")
					}
					return mockJSON(test.body), nil
				})
				got := g.exchange(context.Background(), c, "fixture")
				if got.Subject != test.want || test.want != "" && (got.Name != "小明" || got.Picture != "https://cdn.example.test/avatar") {
					t.Fatalf("got %+v", got)
				}
			}
		})
	}
}
