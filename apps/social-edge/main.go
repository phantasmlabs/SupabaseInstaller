package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/socialedge"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		for _, addr := range []string{"127.0.0.1:8443", "127.0.0.1:3128"} {
			conn, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				os.Exit(1)
			}
			conn.Close()
		}
		return
	}
	login, admin := os.Getenv("SOCIAL_GATEWAY_ORIGIN"), os.Getenv("HA_SOCIAL_ADMIN_ORIGIN")
	manager, e := netip.ParseAddr(os.Getenv("MANAGER_IP"))
	ip, err := netip.ParseAddr(os.Getenv("LOGIN_IP"))
	serverID := os.Getenv("HA_SOCIAL_SERVER_ID")
	bind, bindErr := netip.ParseAddr(os.Getenv("BIND_IP"))
	if bindErr != nil || !bind.Is4() || !bind.IsPrivate() || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(serverID) || e != nil || err != nil || !manager.IsPrivate() || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() || !contracts.SocialHTTPSOrigin(login) || !contracts.SocialHTTPSOrigin(admin) || login == admin {
		log.Fatal("invalid edge configuration")
	}
	upstream, _ := url.Parse("http://managed-gateway:8080")
	d := net.Dialer{Timeout: 4 * time.Second}
	server := func(addr string, h http.Handler) *http.Server {
		return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 12 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 16384}
	}
	go func() {
		log.Fatal(server(":3128", socialedge.Tunnel(login[8:], func(c context.Context) (net.Conn, error) {
			return d.DialContext(c, "tcp", netip.AddrPortFrom(ip, 443).String())
		})).ListenAndServe())
	}()
	log.Fatal(server(":8443", socialedge.Admin(admin[8:], manager, upstream, login, serverID)).ListenAndServeTLS("/tls/server.crt", "/tls/server.key"))
}
