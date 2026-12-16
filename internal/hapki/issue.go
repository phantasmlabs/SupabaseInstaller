// Package hapki issues short-lived mutual TLS identities for one isolated
// three-member coordination network. It never writes or retains CA keys.
package hapki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"
)

// Bundle contains PEM files keyed by basename. Issue generates fresh trust
// roots for every invocation, including retries with the same scope.
type Bundle struct {
	Members [3]Member         `json:"-" yaml:"-"`
	Probe   map[string][]byte `json:"-" yaml:"-"`
	RejoinA map[string][]byte `json:"-" yaml:"-"`
}

type Member struct {
	Etcd    map[string][]byte `json:"-" yaml:"-"`
	Patroni map[string][]byte `json:"-" yaml:"-"`
}

// Format catches Go syntax and numeric formatting as well as ordinary logs.
func (Bundle) Format(w fmt.State, _ rune) { _, _ = w.Write([]byte("[redacted PKI bundle]")) }
func (Member) Format(w fmt.State, _ rune) { _, _ = w.Write([]byte("[redacted PKI member]")) }
func (Bundle) LogValue() slog.Value       { return slog.StringValue("[redacted PKI bundle]") }
func (Member) LogValue() slog.Value       { return slog.StringValue("[redacted PKI member]") }

// Clear zeroes the owned PEM buffers and drops all entries. The caller is
// responsible for any copies it has already made.
func (b *Bundle) Clear() {
	if b == nil {
		return
	}
	wipe := func(files map[string][]byte) {
		for _, data := range files {
			clear(data)
		}
		clear(files)
	}
	for _, m := range b.Members {
		wipe(m.Etcd)
		wipe(m.Patroni)
	}
	wipe(b.Probe)
	wipe(b.RejoinA)
	*b = Bundle{}
}

var scopeName = regexp.MustCompile("^sbi-ha-[0-9a-f]{32}$")

// ExpiresAt includes the clock skew allowance in the 24 hour lifetime.
func ExpiresAt(now time.Time) time.Time {
	return now.UTC().Truncate(time.Second).Add(24*time.Hour - 5*time.Minute)
}

// Issue backdates the validity window slightly for host clock skew. The
// allowance is part of the 24-hour lifetime. All files are issued in memory.
func Issue(scope string, now time.Time) (*Bundle, error) {
	return issue(scope, now, true)
}

// IssueMembers omits the probe and replacement identities used by the
// isolated lab. No entity outside the three Agents needs a client key.
func IssueMembers(scope string, now time.Time) (*Bundle, error) {
	return issue(scope, now, false)
}

func issue(scope string, now time.Time, lab bool) (*Bundle, error) {
	now = now.UTC().Truncate(time.Second)
	start := now.Add(-5 * time.Minute)
	end := ExpiresAt(now)
	if !scopeName.MatchString(scope) || now.IsZero() || start.Year() < 1950 || end.Year() > 9999 ||
		!start.Before(now) || !now.Before(end) {
		return nil, errors.New("invalid HA certificate scope or time")
	}
	server, err := newAuthority(scope, "server", start, end, x509.ExtKeyUsageServerAuth)
	if err != nil {
		return nil, err
	}
	peer, err := newAuthority(scope, "peer", start, end, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	if err != nil {
		return nil, err
	}
	client, err := newAuthority(scope, "client", start, end, x509.ExtKeyUsageClientAuth)
	if err != nil {
		return nil, err
	}
	b := &Bundle{}
	if lab {
		b.Probe = map[string][]byte{"server-ca.crt": bytes.Clone(server.pem)}
		b.RejoinA = map[string][]byte{"server-ca.crt": bytes.Clone(server.pem)}
		if err := client.issue(b.Probe, "client", "probe", ""); err != nil {
			b.Clear()
			return nil, err
		}
		// The replacement keeps the network alias but never receives A's original
		// credentials. Stopping the old member remains the runner's responsibility.
		if err := client.issue(b.RejoinA, "client", "rejoin-A", "pg-a"); err != nil {
			b.Clear()
			return nil, err
		}
	}
	for i := range b.Members {
		m := &b.Members[i]
		m.Etcd = map[string][]byte{"peer-ca.crt": bytes.Clone(peer.pem), "client-ca.crt": bytes.Clone(client.pem)}
		m.Patroni = map[string][]byte{"server-ca.crt": bytes.Clone(server.pem)}
		seat, suffix := string(rune('A'+i)), string(rune('a'+i))
		for _, leaf := range []struct {
			ca                   *authority
			files                map[string][]byte
			name, identity, host string
		}{
			{server, m.Etcd, "server", seat, "dcs-" + suffix},
			{peer, m.Etcd, "peer", seat, "dcs-" + suffix},
			{client, m.Patroni, "client", seat, "pg-" + suffix},
			// etcd's gRPC gateway dials its own client listener. Give that
			// dialer a separate identity instead of enabling clientAuth on the server.
			{client, m.Etcd, "gateway", "gateway-" + seat, ""},
		} {
			if err := leaf.ca.issue(leaf.files, leaf.name, leaf.identity, leaf.host); err != nil {
				b.Clear()
				return nil, err
			}
		}
	}
	return b, nil
}

type authority struct {
	scope, role string
	cert        *x509.Certificate
	key         *ecdsa.PrivateKey
	pem         []byte
}

func newAuthority(scope, role string, start, end time.Time, purposes ...x509.ExtKeyUsage) (*authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		Subject:   pkix.Name{CommonName: scope + ":" + role + "-ca"},
		NotBefore: start, NotAfter: end, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, ExtKeyUsage: purposes,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &authority{scope: scope, role: role, cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
}

func (ca *authority) issue(files map[string][]byte, name, seat, host string, aliases ...string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	template := &x509.Certificate{
		Subject:   pkix.Name{CommonName: ca.scope + ":" + ca.role + ":" + seat, OrganizationalUnit: []string{seat}},
		NotBefore: ca.cert.NotBefore, NotAfter: ca.cert.NotAfter, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: ca.cert.ExtKeyUsage,
	}
	if host != "" {
		template.DNSNames = append([]string{host}, aliases...)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	defer clear(private)
	files[name+".crt"] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	files[name+".key"] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	return nil
}
