package hapki

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func rootsFor(t *testing.T, raw []byte) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(certFromPEM(t, raw))
	return pool
}

func tlsEndpoints(t *testing.T, from, to map[string][]byte, host string, peer bool) (*tls.Config, *tls.Config) {
	t.Helper()
	local, remote := "client", "server"
	if peer {
		local, remote = "peer", "peer"
	}
	at := func() time.Time { return issuedAt }
	return &tls.Config{
		Time: at, ServerName: host, MinVersion: tls.VersionTLS12,
		RootCAs: rootsFor(t, from[remote+"-ca.crt"]), Certificates: []tls.Certificate{keyPair(t, from, local)},
	}, &tls.Config{
		Time: at, MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, SessionTicketsDisabled: true,
		ClientCAs: rootsFor(t, to[local+"-ca.crt"]), Certificates: []tls.Certificate{keyPair(t, to, remote)},
	}
}

// Use a real TLS exchange over an in-memory pipe. The client must receive one
// server byte because TLS 1.3 can reject its certificate after its own handshake.
func exchange(t *testing.T, client, server *tls.Config) error {
	t.Helper()
	left, right := net.Pipe()
	until := time.Now().Add(5 * time.Second)
	_ = left.SetDeadline(until)
	_ = right.SetDeadline(until)
	done := make(chan error, 1)
	go func() {
		conn := tls.Server(right, server)
		err := conn.Handshake()
		if err == nil {
			_, err = conn.Write([]byte{1})
		}
		right.Close()
		done <- err
	}()
	conn := tls.Client(left, client)
	err := conn.Handshake()
	if err == nil {
		_, err = io.ReadFull(conn, make([]byte, 1))
	}
	left.Close()
	err = errors.Join(err, <-done)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("TLS test timed out")
	}
	return err
}

func TestMutualTLSAcrossThreeMembers(t *testing.T) {
	b := issueFixture(t, testScope)
	for i, to := range b.Members {
		host := "dcs-" + string(rune('a'+i))
		for _, from := range b.Members {
			client, server := tlsEndpoints(t, from.Patroni, to.Etcd, host, false)
			if err := exchange(t, client, server); err != nil {
				t.Fatalf("Patroni to %s: %v", host, err)
			}
			client, server = tlsEndpoints(t, from.Etcd, to.Etcd, host, true)
			if err := exchange(t, client, server); err != nil {
				t.Fatalf("peer to %s: %v", host, err)
			}
		}
		client, server := tlsEndpoints(t, b.Probe, to.Etcd, host, false)
		client.MaxVersion = tls.VersionTLS12
		if err := exchange(t, client, server); err != nil {
			t.Fatalf("probe to %s: %v", host, err)
		}
		client, server = tlsEndpoints(t, b.RejoinA, to.Etcd, host, false)
		if err := exchange(t, client, server); err != nil {
			t.Fatalf("replacement pg-a to %s: %v", host, err)
		}
		client, server = tlsEndpoints(t, to.Patroni, to.Etcd, host, false)
		client.Certificates = []tls.Certificate{keyPair(t, to.Etcd, "gateway")}
		if err := exchange(t, client, server); err != nil {
			t.Fatalf("gateway to %s: %v", host, err)
		}
	}
}

func TestRejoinAAfterOriginalSeatIsRemoved(t *testing.T) {
	b := issueFixture(t, testScope)
	for _, files := range []map[string][]byte{b.Members[0].Etcd, b.Members[0].Patroni} {
		for _, data := range files {
			clear(data)
		}
		clear(files)
	}
	for i, host := range []string{"dcs-b", "dcs-c"} {
		client, server := tlsEndpoints(t, b.RejoinA, b.Members[i+1].Etcd, host, false)
		if err := exchange(t, client, server); err != nil {
			t.Fatalf("replacement depended on the removed seat to reach %s: %v", host, err)
		}
	}
}

// Force presentation even when the certificate's issuer is absent from the
// receiver's CA list. This tests rejection by the server itself.
func present(client *tls.Config, pair tls.Certificate) {
	client.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
}

func TestMutualTLSRejectsWrongNamesIdentitiesAndUsage(t *testing.T) {
	b := issueFixture(t, testScope)
	foreign := issueFixture(t, "sbi-ha-"+strings.Repeat("a", 32))
	reissued := issueFixture(t, testScope)
	from, to := b.Members[0], b.Members[1]
	endpoints := func() (*tls.Config, *tls.Config) {
		return tlsEndpoints(t, from.Patroni, to.Etcd, "dcs-b", false)
	}
	for _, host := range []string{"dcs-a", "pg-b", "127.0.0.1"} {
		c, s := endpoints()
		c.ServerName = host
		var hostname x509.HostnameError
		if err := exchange(t, c, s); !errors.As(err, &hostname) {
			t.Fatalf("wrong host %s was not rejected by hostname verification: %v", host, err)
		}
	}
	for _, other := range []*Bundle{foreign, reissued} {
		c, s := endpoints()
		c.RootCAs = rootsFor(t, other.Probe["server-ca.crt"])
		var untrusted x509.UnknownAuthorityError
		if err := exchange(t, c, s); !errors.As(err, &untrusted) {
			t.Fatalf("accepted server from another issuance: %v", err)
		}
		c, s = endpoints()
		present(c, keyPair(t, other.Probe, "client"))
		if err := exchange(t, c, s); !errors.As(err, &untrusted) {
			t.Fatalf("accepted client from another issuance: %v", err)
		}
		c, s = tlsEndpoints(t, from.Etcd, to.Etcd, "dcs-b", true)
		present(c, keyPair(t, other.Members[0].Etcd, "peer"))
		if err := exchange(t, c, s); !errors.As(err, &untrusted) {
			t.Fatalf("accepted peer from another issuance: %v", err)
		}
	}
	c, s := endpoints()
	c.Certificates = nil
	if err := exchange(t, c, s); err == nil {
		t.Fatal("client certificate was optional")
	}
	c, s = endpoints()
	present(c, keyPair(t, from.Etcd, "peer"))
	var untrusted x509.UnknownAuthorityError
	if err := exchange(t, c, s); !errors.As(err, &untrusted) {
		t.Fatalf("peer used the client interface: %v", err)
	}
	c, s = tlsEndpoints(t, from.Etcd, to.Etcd, "dcs-b", true)
	present(c, keyPair(t, from.Patroni, "client"))
	if err := exchange(t, c, s); !errors.As(err, &untrusted) {
		t.Fatalf("Patroni joined the peer network: %v", err)
	}
	// Even accidentally trusting the wrong CA must not give a leaf its
	// missing extended key usage.
	c, s = endpoints()
	present(c, keyPair(t, from.Etcd, "server"))
	s.ClientCAs = rootsFor(t, from.Patroni["server-ca.crt"])
	var invalid x509.CertificateInvalidError
	if err := exchange(t, c, s); !errors.As(err, &invalid) || invalid.Reason != x509.IncompatibleUsage {
		t.Fatalf("serverAuth leaf authenticated as a client: %v", err)
	}
	c, s = endpoints()
	s.Certificates = []tls.Certificate{keyPair(t, to.Patroni, "client")}
	c.RootCAs = rootsFor(t, to.Etcd["client-ca.crt"])
	c.ServerName = "pg-b"
	if err := exchange(t, c, s); !errors.As(err, &invalid) || invalid.Reason != x509.IncompatibleUsage {
		t.Fatalf("clientAuth leaf authenticated as a server: %v", err)
	}
}

func TestMutualTLSValidityWindow(t *testing.T) {
	b := issueFixture(t, testScope)
	for _, offset := range []time.Duration{-6 * time.Minute, -4 * time.Minute, 23 * time.Hour, 24 * time.Hour} {
		for _, serverClock := range []bool{false, true} {
			c, s := tlsEndpoints(t, b.Probe, b.Members[0].Etcd, "dcs-a", false)
			clock := func() time.Time { return issuedAt.Add(offset) }
			if serverClock {
				s.Time = clock
			} else {
				c.Time = clock
			}
			err := exchange(t, c, s)
			var invalid x509.CertificateInvalidError
			if offset < -5*time.Minute || offset >= 24*time.Hour {
				if !errors.As(err, &invalid) || invalid.Reason != x509.Expired {
					t.Fatalf("out-of-window credential did not fail time verification: %v", err)
				}
			} else if err != nil {
				t.Fatalf("valid credential failed with clock offset %s: %v", offset, err)
			}
		}
	}
}
