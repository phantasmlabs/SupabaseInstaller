//go:build sociallab

// Disposable offline fixture. Never linked into Manager or its public gateway.
package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	tlsconfig "crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/socialstate"
	"supabase-manager/internal/social"
	"supabase-manager/internal/socialedge"
)

type mock struct {
	provider      string
	app, platform *rsa.PrivateKey
}

func (m mock) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	code := r.Form.Get("code")
	endpoints := map[string]string{"douyin": "open.douyin.com/oauth/access_token/", "tiktok": "open.tiktokapis.com/v2/oauth/token/", "wechat": "api.weixin.qq.com/sns/oauth2/access_token", "weibo": "api.weibo.com/oauth2/access_token", "taobao": "oauth.taobao.com/token", "alipay": "openapi.alipay.com/gateway.do"}
	profiles := map[string]string{"douyin": "open.douyin.com/oauth/userinfo/", "tiktok": "open.tiktokapis.com/v2/user/info/", "wechat": "api.weixin.qq.com/sns/userinfo", "weibo": "api.weibo.com/2/users/show.json", "taobao": "eco.taobao.com/router/rest", "alipay": "openapi.alipay.com/gateway.do"}
	profile := code == ""
	if profile {
		endpoints = profiles
	}
	if m.provider == "multi" {
		for name, endpoint := range endpoints {
			if r.URL.Host+r.URL.Path == endpoint {
				m.provider = name
				break
			}
		}
	}
	if r.URL.Scheme != "https" || endpoints[m.provider] != r.URL.Host+r.URL.Path {
		return nil, io.EOF
	}
	if profile {
		access := r.Form.Get("access_token")
		switch m.provider {
		case "douyin":
			var body struct {
				Access string `json:"access_token"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				return nil, io.EOF
			}
			access = body.Access
		case "tiktok":
			access = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		case "alipay":
			access = r.PostForm.Get("auth_token")
		case "taobao":
			access = strings.Replace(r.PostForm.Get("nick"), "taobao-", "mock-", 1)
		}
		var ok bool
		if code, ok = strings.CutPrefix(access, "mock-"); !ok || code == "no-profile" {
			return nil, io.EOF
		}
	}
	id := "9007199254740993"
	if code == "second" {
		id = "9007199254740994"
	} else if code == "link" {
		id = "9007199254740995"
	} else if code != "fixture" && code != "no-profile" {
		return nil, io.EOF
	}
	access, name := "mock-"+code, m.provider+"-"+code
	avatar := "https://cdn.example.test/" + name + ".jpg"
	var body string
	switch m.provider {
	case "wechat":
		body = `{"access_token":"` + access + `","openid":"offline-` + code + `"}`
		if profile {
			body = `{"openid":"offline-` + code + `","nickname":"` + name + `","headimgurl":"` + avatar + `"}`
		}
	case "weibo":
		body = `{"access_token":"` + access + `","uid":` + id + `}`
		if profile {
			body = `{"id":` + id + `,"screen_name":"` + name + `","avatar_large":"` + avatar + `"}`
		}
	case "douyin":
		body = `{"data":{"error_code":0,"access_token":"` + access + `","open_id":"` + id + `"}}`
		if profile {
			body = `{"err_no":0,"data":{"error_code":"0","open_id":"` + id + `","nickname":"` + name + `","avatar":"` + avatar + `"}}`
		}
	case "tiktok":
		body = `{"access_token":"` + access + `","open_id":"` + id + `"}`
		if profile {
			body = `{"error":{"code":"ok"},"data":{"user":{"open_id":"` + id + `","display_name":"` + name + `","avatar_url":"` + avatar + `"}}}`
		}
	case "taobao":
		body = `{"access_token":"` + access + `","taobao_user_id":"` + id + `","taobao_user_nick":"` + name + `"}`
		if profile {
			body = `{"user_avatar_get_response":{"avatar":"` + avatar + `"}}`
		}
	case "alipay":
		f := r.PostForm
		sig, err := base64.StdEncoding.DecodeString(f.Get("sign"))
		method := "alipay.system.oauth.token"
		if profile {
			method = "alipay.user.info.share"
		}
		if err != nil || f.Get("sign_type") != "RSA2" || f.Get("method") != method {
			return nil, io.EOF
		}
		var fields []string
		for k := range f {
			if k != "sign" && f.Get(k) != "" {
				fields = append(fields, k+"="+f.Get(k))
			}
		}
		sort.Strings(fields)
		digest := sha256.Sum256([]byte(strings.Join(fields, "&")))
		if rsa.VerifyPKCS1v15(&m.app.PublicKey, crypto.SHA256, digest[:], sig) != nil {
			return nil, io.EOF
		}
		data := `{"access_token":"` + access + `","open_id":"` + id + `"}`
		if profile {
			data = `{"code":"10000","open_id":"` + id + `","nick_name":"` + name + `","avatar":"` + avatar + `"}`
		}
		hash := sha256.Sum256([]byte(data))
		signed, err := rsa.SignPKCS1v15(rand.Reader, m.platform, crypto.SHA256, hash[:])
		if err != nil {
			return nil, err
		}
		body = `{"` + strings.ReplaceAll(method, ".", "_") + `_response":` + data + `,"sign":"` + base64.StdEncoding.EncodeToString(signed) + `"}`
	default:
		return nil, io.EOF
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func main() {
	if os.Getenv("K3S_GATEWAY") == "1" {
		serveK3sGateway()
		return
	}
	if os.Getenv("K3S_LAB") == "1" {
		serveK3sManager()
		return
	}
	if os.Getenv("PROVISIONER_HEALTH_STUB") == "1" {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
		panic(http.ListenAndServe(":9090", mux))
	}
	tls := func(addr string, h http.Handler) {
		log.Fatal(http.ListenAndServeTLS(addr, "/tmp/server.crt", "/tmp/server.key", h))
	}
	if os.Getenv("EDGE") == "1" {
		serveEdge(tls)
		return
	}
	provider := os.Getenv("LAB_PROVIDER")
	if provider == "" {
		provider = "wechat"
	}
	m := &mock{provider: provider}
	http.DefaultTransport = m
	var db social.Grants
	if os.Getenv("USE_MANAGER") == "1" {
		db = social.NewBridge(social.SocketPath)
	} else {
		key := make([]byte, 32)
		rand.Read(key)
		cipher, _ := secrets.NewCipher(key)
		local, e := socialstate.Open("/tmp/grants.db", cipher)
		if e != nil {
			panic(e)
		}
		db = local
	}
	configs := map[string]social.Config{}
	for _, name := range []string{"wechat", "weibo", "alipay", "taobao", "douyin", "tiktok"} {
		if provider != "multi" && provider != name {
			continue
		}
		provider := name
		cfg := social.Config{Provider: provider, ClientID: "client", ClientSecret: os.Getenv("SECRET"), Generation: "v1", Base: "https://login.example.test/" + provider + "/ha.0123456789abcdef0123456789abcdef", Redirect: "https://api.example.test/auth/v1/callback", Enabled: true, AppID: "wx12345678", AppSecret: "fake"}
		if provider != "wechat" {
			cfg.AppID = "1234567890123456"
		}
		if provider == "alipay" {
			var err error
			m.app, err = rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			m.platform, err = rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			pub, err := x509.MarshalPKIXPublicKey(&m.platform.PublicKey)
			if err != nil {
				panic(err)
			}
			cfg.AppSecret = base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(m.app))
			cfg.PublicKey = base64.StdEncoding.EncodeToString(pub)
		}
		if !cfg.Valid() {
			panic("invalid fixture")
		}
		configs[name] = cfg
	}
	lookup := func(_ context.Context, id, channel string) (social.Config, error) {
		cfg, ok := configs[channel]
		if !ok || id != "ha.0123456789abcdef0123456789abcdef" {
			return social.Config{}, io.EOF
		}
		return cfg, nil
	}
	socket, err := social.Listen("/tmp/grants.sock")
	if err != nil {
		panic(err)
	}
	roots := x509.NewCertPool()
	pem, _ := os.ReadFile("/tmp/server.crt")
	if !roots.AppendCertsFromPEM(pem) {
		panic("missing root")
	}
	client := http.Client{Transport: &http.Transport{TLSClientConfig: &tlsconfig.Config{RootCAs: roots, ServerName: "admin.example.test"}, DisableKeepAlives: true}}
	probe := func(ctx context.Context, id string, c social.Config) bool {
		req, _ := http.NewRequestWithContext(ctx, "GET", "https://social-edge:8443/auth/v1/admin/custom-providers/custom:"+c.Provider, nil)
		req.Host = "admin.example.test"
		req.Header.Set("Authorization", "Bearer "+os.Getenv("PROBE_JWT"))
		active := &client
		if pair, readErr := os.ReadFile("/tmp/edges"); readErr == nil {
			transport, e := socialedge.AdminTransport("admin.example.test", string(pair))
			if e != nil {
				return false
			}
			active = &http.Client{Transport: transport}
			req.URL.Host = "admin.example.test"
		}
		res, err := active.Do(req)
		if err == nil {
			defer res.Body.Close()
			var data struct {
				Enabled bool
				Client  string `json:"client_id"`
			}
			if res.StatusCode == 200 && json.NewDecoder(res.Body).Decode(&data) == nil && data.Enabled && data.Client == c.ClientID {
				return true
			}
		}
		os.WriteFile("/tmp/blocked", []byte("yes"), 0600)
		return false
	}
	go http.Serve(socket, social.CallbackHandler(social.ConfigHandler(lookup, db), lookup, probe))
	for _, port := range []string{":4443", ":4444", ":443"} {
		go tls(port, social.NewBridge("/tmp/grants.sock").Handler())
	}
	select {}
}
func serveEdge(tls func(string, http.Handler)) {
	upstream, _ := url.Parse("http://127.0.0.1:8800")
	auth, _ := url.Parse("http://social-auth:9999")
	go http.ListenAndServe("127.0.0.1:8800", http.StripPrefix("/auth/v1", &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(auth) }, Transport: &http.Transport{}}))
	admin := func(ip string) http.Handler {
		return socialedge.Admin("admin.example.test", netip.MustParseAddr(ip), upstream, "https://login.example.test", "0123456789abcdef0123456789abcdef")
	}
	first, second := admin(os.Getenv("PROBE")), admin(os.Getenv("LOGIN"))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if host == os.Getenv("PROBE") {
			first.ServeHTTP(w, r)
		} else {
			second.ServeHTTP(w, r)
		}
	})
	go tls(":443", handler)
	go tls(":8443", handler)
	log.Fatal(http.ListenAndServe(":3128", socialedge.Tunnel("login.example.test", func(ctx context.Context) (net.Conn, error) {
		os.WriteFile("/tmp/tunnel", []byte("ok"), 0600)
		return net.DialTimeout("tcp", "social-login:443", time.Second)
	})))
}
