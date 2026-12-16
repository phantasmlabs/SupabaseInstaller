package hapki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"errors"
	"slices"
	"strings"
	"time"
)

var errPostgresIdentity = errors.New("invalid PostgreSQL TLS identity")

// IssuePostgres creates a separate server-only root for SQL connections.
// The caller owns the PEM buffers and should clear them after delivery.
func IssuePostgres(scope string, now time.Time) ([3]map[string][]byte, error) {
	var members [3]map[string][]byte
	end := ExpiresAt(now)
	start := end.Add(-24 * time.Hour)
	if !scopeName.MatchString(scope) || now.IsZero() || start.Year() < 1950 || end.Year() > 9999 ||
		!start.Before(now) || !now.Before(end) {
		return members, errPostgresIdentity
	}
	ca, err := newAuthority(scope, "pg", start, end, x509.ExtKeyUsageServerAuth)
	if err != nil {
		return members, err
	}
	for i := range members {
		members[i] = map[string][]byte{"pg-ca.crt": bytes.Clone(ca.pem)}
		seat := string(rune('A' + i))
		if err := ca.issue(members[i], "pg-server", seat, "pg-"+strings.ToLower(seat), "writer-a", "writer-b", "writer-c"); err != nil {
			for _, files := range members {
				clear(files["pg-server.key"])
			}
			return [3]map[string][]byte{}, err
		}
	}
	return members, nil
}

// VerifyPostgres checks one seat's complete file set. The authenticated
// Manager channel supplies the root. The SQL client must pin it and use
// the same pg-<seat> hostname with sslmode=verify-full.
func VerifyPostgres(scope, seat string, files map[string][]byte, expiresAt, now time.Time) error {
	if !scopeName.MatchString(scope) || len(seat) != 1 || seat[0] < 'A' || seat[0] > 'C' ||
		len(files) != 3 || !now.Before(expiresAt) || now.Before(expiresAt.Add(-24*time.Hour)) {
		return errPostgresIdentity
	}
	parse := func(name, cn string) *x509.Certificate {
		c, err := x509.ParseCertificate(singlePEM(files[name], "CERTIFICATE"))
		if err != nil || c.Subject.CommonName != scope+":"+cn || !c.BasicConstraintsValid ||
			!c.NotAfter.Equal(expiresAt) || !c.NotBefore.Equal(expiresAt.Add(-24*time.Hour)) ||
			!slices.Equal(c.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) ||
			len(c.UnknownExtKeyUsage)+len(c.IPAddresses)+len(c.URIs)+len(c.EmailAddresses) != 0 {
			return nil
		}
		key, ok := c.PublicKey.(*ecdsa.PublicKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil
		}
		return c
	}
	ca := parse("pg-ca.crt", "pg-ca")
	if ca == nil || !ca.IsCA || !ca.MaxPathLenZero || len(ca.DNSNames) != 0 ||
		ca.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign ||
		!bytes.Equal(ca.RawIssuer, ca.RawSubject) || ca.CheckSignatureFrom(ca) != nil {
		return errPostgresIdentity
	}
	host := "pg-" + strings.ToLower(seat)
	leaf := parse("pg-server.crt", "pg:"+seat)
	if leaf == nil || leaf.IsCA || leaf.KeyUsage != x509.KeyUsageDigitalSignature ||
		!slices.Equal(leaf.Subject.OrganizationalUnit, []string{seat}) ||
		// Accept previously installed single-name certificates during upgrades.
		(!slices.Equal(leaf.DNSNames, []string{host}) && !slices.Equal(leaf.DNSNames, []string{host, "writer-a", "writer-b", "writer-c"})) ||
		bytes.Equal(ca.RawSubjectPublicKeyInfo, leaf.RawSubjectPublicKeyInfo) {
		return errPostgresIdentity
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, DNSName: host}); err != nil {
		return errPostgresIdentity
	}
	raw := singlePEM(files["pg-server.key"], "PRIVATE KEY")
	private, err := x509.ParsePKCS8PrivateKey(raw)
	clear(raw)
	key, ok := private.(*ecdsa.PrivateKey)
	if err != nil || !ok || !key.PublicKey.Equal(leaf.PublicKey) {
		return errPostgresIdentity
	}
	return nil
}
