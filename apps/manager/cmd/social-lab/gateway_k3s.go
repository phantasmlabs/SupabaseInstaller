//go:build sociallab

package main

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"supabase-manager/internal/social"
	"supabase-manager/internal/socialedge"
)

// Only the external platform exchange is simulated. Use the same remote
// bridge, HTTP handlers and one-shot grant checks as the gateway binary.
func serveK3sGateway() {
	key := func(name string) *rsa.PrivateKey {
		data, err := os.ReadFile("/run/alipay/" + name + ".key")
		if err != nil {
			panic(err)
		}
		block, _ := pem.Decode(data)
		if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return k
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			panic(err)
		}
		return k.(*rsa.PrivateKey)
	}
	http.DefaultTransport = mock{provider: "multi", app: key("app"), platform: key("platform")}
	bridge, err := social.NewRemoteBridge(os.Getenv("SOCIAL_BRIDGE_URL"), "/run/social-tls")
	if err != nil {
		panic(err)
	}
	h := bridge.Handler()
	go func() { log.Fatal(http.ListenAndServeTLS(":4443", "/run/login/tls.crt", "/run/login/tls.key", h)) }()
	go func() {
		log.Fatal(http.ListenAndServe(":3128", socialedge.Tunnel("login.example.com", func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", "127.0.0.1:4443")
		})))
	}()
	log.Fatal(http.ListenAndServe(":8081", h))
}
