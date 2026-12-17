// Package socialedge provides two narrowly scoped listeners for an isolated HA network.
package socialedge

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"time"
)

var channel = regexp.MustCompile(`^/auth/v1/admin/custom-providers(/custom:(wechat|alipay|taobao|weibo|douyin|tiktok))?$`)

func Admin(host string, manager netip.Addr, upstream *url.URL, login, server string) http.Handler {
	proxy := &httputil.ReverseProxy{Transport: &http.Transport{ResponseHeaderTimeout: 10 * time.Second}, Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(upstream)
		p.Out.Header = make(http.Header)
		for _, k := range []string{"Authorization", "Apikey", "Content-Type"} {
			p.Out.Header.Set(k, p.In.Header.Get(k))
		}
	}, ModifyResponse: func(r *http.Response) error {
		r.Header.Del("Set-Cookie")
		r.Header.Del("Location")
		return nil
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || addr.Addr().Unmap() != manager || r.Host != host || r.TLS == nil || r.TLS.ServerName != host || !channel.MatchString(r.URL.Path) || r.RequestURI != r.URL.Path || r.Header.Get("Authorization") == "" || r.Header.Get("Upgrade") != "" {
			w.WriteHeader(403)
			return
		}
		if (r.URL.Path == "/auth/v1/admin/custom-providers" && r.Method != "POST") || (r.URL.Path != "/auth/v1/admin/custom-providers" && r.Method != "GET" && r.Method != "PUT") {
			w.WriteHeader(405)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		if r.Method != "GET" && !registration(r, login, server) {
			w.WriteHeader(400)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// The dialer receives no request-controlled address. TLS stays end to end.
func Tunnel(login string, dial func(context.Context) (net.Conn, error)) http.Handler {
	slots := make(chan struct{}, 128)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.RequestURI != login+":443" || r.Host != r.RequestURI || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			w.WriteHeader(403)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.WriteHeader(503)
			return
		}
		out, err := dial(r.Context())
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer out.Close()
		in, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer in.Close()
		deadline := time.Now().Add(20 * time.Second)
		in.SetDeadline(deadline)
		out.SetDeadline(deadline)
		if _, err = in.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			return
		}
		go func() { io.Copy(out, buf.Reader); out.Close() }()
		io.Copy(in, out)
	})
}
