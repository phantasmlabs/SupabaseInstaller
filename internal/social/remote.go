package social

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
)

const BridgeTLSDir = "/run/social-tls"

// Use a dedicated CA. Neither the cluster's default trust store nor system
// roots grant access to the credential and one-time exchange endpoints.
func bridgeTLS(dir string) (*tls.Config, error) {
	pem, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid bridge CA")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{cert},
	}, nil
}

// ListenRemote is only for the private config mux. Require the specific
// gateway identity even when another workload has a certificate from this CA.
func ListenRemote(addr, dir string) (net.Listener, error) {
	cfg, err := bridgeTLS(dir)
	if err != nil {
		return nil, err
	}
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.ClientCAs = cfg.RootCAs
	cfg.VerifyConnection = func(s tls.ConnectionState) error {
		if len(s.VerifiedChains) == 0 || !slices.Contains(s.PeerCertificates[0].DNSNames, "oauth-gateway") {
			return errors.New("unexpected gateway identity")
		}
		return nil
	}
	return tls.Listen("tcp", addr, cfg)
}

// NewRemoteBridge routes every operation, including readiness and audit, to
// the same private Manager service. No local grant fallback or POST retries.
func NewRemoteBridge(origin, dir string) (*Bridge, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || origin != "https://"+u.Host || u.Port() == "0" {
		return nil, errors.New("expected HTTPS bridge origin")
	}
	cfg, err := bridgeTLS(dir)
	if err != nil {
		return nil, err
	}
	return newBridge(origin, &http.Transport{TLSClientConfig: cfg}), nil
}
