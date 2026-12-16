package socialedge

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// Pin both private destinations while preserving the configured certificate
// name. Fail over only before any HTTP request bytes have been sent.
func AdminTransport(host, pair string) (*http.Transport, error) {
	t := &http.Transport{DisableKeepAlives: true}
	if pair == "" {
		return t, nil
	}
	a, b, ok := strings.Cut(pair, ",")
	ips := [2]string{a, b}
	if !ok || a == b {
		return nil, errors.New("expected two distinct edge IPs")
	}
	for _, raw := range ips {
		ip, err := netip.ParseAddr(raw)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return nil, errors.New("expected private IPv4 edges")
		}
	}
	t.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != host+":443" {
			return nil, errors.New("unexpected admin host")
		}
		d := tls.Dialer{Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
		return connectEdge(ctx, ips, func(ctx context.Context, ip string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", ip+":443")
		})
	}
	return t, nil
}

func connectEdge(ctx context.Context, ips [2]string, dial func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	for _, ip := range ips {
		attempt, cancel := context.WithTimeout(ctx, 950*time.Millisecond)
		conn, err := dial(attempt, ip)
		cancel()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("admin edges unavailable")
}
