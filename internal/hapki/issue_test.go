package hapki

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

const testScope = "sbi-ha-0123456789abcdef0123456789abcdef"

var issuedAt = time.Date(2026, 12, 13, 9, 30, 0, 123456789, time.FixedZone("UTC+8", 8*3600))

func issueFixture(t *testing.T, scope string) *Bundle {
	t.Helper()
	b, err := Issue(scope, issuedAt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Clear)
	return b
}

func certFromPEM(t *testing.T, raw []byte) *x509.Certificate {
	t.Helper()
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		t.Fatal("expected one certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func keyPair(t *testing.T, files map[string][]byte, name string) tls.Certificate {
	t.Helper()
	crt, key := files[name+".crt"], files[name+".key"]
	block, rest := pem.Decode(key)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 {
		t.Fatal("expected exactly one unencrypted PKCS#8 key")
	}
	pair, err := tls.X509KeyPair(crt, key)
	if err != nil || len(pair.Certificate) != 1 {
		t.Fatalf("invalid certificate pair for %s", name)
	}
	return pair
}

func TestIssueShapesAndTrustSeparation(t *testing.T) {
	b := issueFixture(t, testScope)
	roots := map[string]*x509.Certificate{
		"server": certFromPEM(t, b.Probe["server-ca.crt"]),
		"peer":   certFromPEM(t, b.Members[0].Etcd["peer-ca.crt"]),
		"client": certFromPEM(t, b.Members[0].Etcd["client-ca.crt"]),
	}
	seen := make(map[string]bool)
	checkUnique := func(c *x509.Certificate) {
		t.Helper()
		key := string(c.RawSubjectPublicKeyInfo)
		if seen[key] || !strings.Contains(c.Subject.CommonName, testScope) || c.NotBefore.After(issuedAt.Add(-4*time.Minute)) ||
			c.NotAfter.Sub(c.NotBefore) > 24*time.Hour || !c.NotAfter.After(issuedAt) || c.SerialNumber.Sign() <= 0 {
			t.Fatal("reused key, unscoped identity or invalid certificate lifetime")
		}
		seen[key] = true
	}
	for _, root := range roots {
		checkUnique(root)
		if !root.IsCA || !root.MaxPathLenZero || root.CheckSignatureFrom(root) != nil {
			t.Fatal("invalid issuing authority")
		}
	}
	checkFiles := func(files map[string][]byte, names ...string) {
		t.Helper()
		if !slices.Equal(slices.Sorted(maps.Keys(files)), names) {
			t.Fatal("unexpected certificate files")
		}
	}
	checkLeaf := func(files map[string][]byte, name, role, seat, host string, usages ...x509.ExtKeyUsage) {
		t.Helper()
		keyPair(t, files, name)
		cert := certFromPEM(t, files[name+".crt"])
		checkUnique(cert)
		var dns []string
		if host != "" {
			dns = []string{host}
		}
		if cert.IsCA || cert.KeyUsage != x509.KeyUsageDigitalSignature || !slices.Equal(cert.ExtKeyUsage, usages) ||
			!slices.Equal(cert.DNSNames, dns) || len(cert.IPAddresses) != 0 || !strings.HasSuffix(cert.Subject.CommonName, ":"+role+":"+seat) {
			t.Fatalf("wrong %s identity for %s", role, seat)
		}
		for name, root := range roots {
			if (cert.CheckSignatureFrom(root) == nil) != (name == role) {
				t.Fatalf("wrong issuer for %s", role)
			}
		}
	}
	for i, m := range b.Members {
		seat, suffix := string(rune('A'+i)), string(rune('a'+i))
		checkFiles(m.Etcd, "client-ca.crt", "gateway.crt", "gateway.key", "peer-ca.crt", "peer.crt", "peer.key", "server.crt", "server.key")
		checkFiles(m.Patroni, "client.crt", "client.key", "server-ca.crt")
		checkLeaf(m.Etcd, "server", "server", seat, "dcs-"+suffix, x509.ExtKeyUsageServerAuth)
		checkLeaf(m.Etcd, "peer", "peer", seat, "dcs-"+suffix, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
		checkLeaf(m.Etcd, "gateway", "client", "gateway-"+seat, "", x509.ExtKeyUsageClientAuth)
		checkLeaf(m.Patroni, "client", "client", seat, "pg-"+suffix, x509.ExtKeyUsageClientAuth)
	}
	checkFiles(b.Probe, "client.crt", "client.key", "server-ca.crt")
	checkLeaf(b.Probe, "client", "client", "probe", "", x509.ExtKeyUsageClientAuth)
	checkFiles(b.RejoinA, "client.crt", "client.key", "server-ca.crt")
	checkLeaf(b.RejoinA, "client", "client", "rejoin-A", "pg-a", x509.ExtKeyUsageClientAuth)
	if len(seen) != 17 {
		t.Fatal("expected three authorities, twelve member keys and separate probe and rejoin keys")
	}
}

func TestIssueRejectsInvalidScopesAndClocks(t *testing.T) {
	for _, scope := range []string{"", "test", strings.ToUpper(testScope), testScope[:len(testScope)-1], testScope + "0", testScope + "\n", "sbi-ha-" + strings.Repeat("/", 32)} {
		if b, err := Issue(scope, issuedAt); err == nil || b != nil {
			t.Fatal("invalid scope issued a credential")
		}
	}
	for _, now := range []time.Time{{}, time.Date(1950, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 12, 31, 12, 0, 0, 0, time.UTC)} {
		if b, err := Issue(testScope, now); err == nil || b != nil {
			t.Fatal("invalid clock issued a credential")
		}
	}
}

func TestBundleRedactionAndClear(t *testing.T) {
	b := issueFixture(t, testScope)
	for _, v := range []any{b, *b, b.Members[0], &b.Members[0]} {
		raw, err := json.Marshal(v)
		if err != nil || string(raw) != "{}" {
			t.Fatal("bundle or member serializes to JSON")
		}
		if got := fmt.Sprintf("%+v %#v %x", v, v, v); !strings.Contains(got, "redacted") || len(got) > 160 {
			t.Fatal("formatter exposed bundle data")
		}
		var out bytes.Buffer
		slog.New(slog.NewJSONHandler(&out, nil)).Info("test", "value", v)
		if !strings.Contains(out.String(), "redacted") || out.Len() > 256 {
			t.Fatal("structured log exposed bundle data")
		}
	}
	files := []map[string][]byte{b.Probe, b.RejoinA}
	for _, m := range b.Members {
		files = append(files, m.Etcd, m.Patroni)
	}
	var buffers [][]byte
	for _, fs := range files {
		for _, raw := range fs {
			buffers = append(buffers, raw)
		}
	}
	b.Clear()
	b.Clear()
	(*Bundle)(nil).Clear()
	for _, fs := range files {
		if len(fs) != 0 {
			t.Fatal("file map survived cleanup")
		}
	}
	for _, raw := range buffers {
		if len(bytes.Trim(raw, "\x00")) != 0 {
			t.Fatal("uncleared credential buffer")
		}
	}
}
