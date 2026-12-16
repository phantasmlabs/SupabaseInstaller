package social

import (
	"bytes"
	"crypto/md5"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"strings"

	"supabase-manager/internal/contracts"
)

// Alipay uses MD5 solely to identify a certificate. Signatures use RSA2.
func certSN(cert *x509.Certificate) string {
	sum := md5.Sum([]byte(cert.Issuer.String() + cert.SerialNumber.String()))
	return hex.EncodeToString(sum[:])
}

func readBundle(raw string, roots bool) ([]*x509.Certificate, error) {
	if len(raw) > 32768 {
		return nil, errors.New("oversize certificate bundle")
	}
	var certs []*x509.Certificate
	data := bytes.TrimSpace([]byte(raw))
	for len(data) > 0 {
		block, rest := pem.Decode(data)
		if !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) || block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("invalid certificate PEM")
		}
		data = bytes.TrimSpace(rest)
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			// Alipay also distributes SM2 roots alongside RSA roots.
			if roots && strings.Contains(err.Error(), "unsupported elliptic curve") {
				continue
			}
			return nil, err
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, errors.New("missing certificate")
	}
	return certs, nil
}

type certificateIDs struct{ app, platform, roots string }

func (c Config) certificates(priv *rsa.PrivateKey) (*rsa.PublicKey, certificateIDs) {
	var empty certificateIDs
	bundle, err := readBundle(c.RootCert, true)
	if err != nil {
		return nil, empty
	}
	trust := x509.NewCertPool()
	var ids []string
	for _, root := range bundle {
		if root.PublicKeyAlgorithm != x509.RSA || (root.SignatureAlgorithm != x509.SHA256WithRSA && root.SignatureAlgorithm != x509.SHA1WithRSA) {
			continue
		}
		if !root.IsCA {
			return nil, empty
		}
		trust.AddCert(root)
		ids = append(ids, certSN(root))
	}
	if len(ids) == 0 {
		return nil, empty
	}
	verify := func(raw string) *x509.Certificate {
		chain, err := readBundle(raw, false)
		if err != nil || chain[0].IsCA {
			return nil
		}
		inter := x509.NewCertPool()
		for _, cert := range chain[1:] {
			inter.AddCert(cert)
		}
		_, err = chain[0].Verify(x509.VerifyOptions{Roots: trust, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
		if err != nil {
			return nil
		}
		return chain[0]
	}
	app, platform := verify(c.AppCert), verify(c.PlatformCert)
	if app == nil || platform == nil || !priv.PublicKey.Equal(app.PublicKey) {
		return nil, empty
	}
	pub, ok := platform.PublicKey.(*rsa.PublicKey)
	if !ok || pub.N.BitLen() != 2048 || pub.Equal(&priv.PublicKey) {
		return nil, empty
	}
	return pub, certificateIDs{certSN(app), certSN(platform), strings.Join(ids, "_")}
}

// Empty secret fields retain stored values during rotation. Switching mode
// removes the other verification material and never falls back on failure.
func (c *Config) Apply(provider string, in contracts.SocialCredentials) bool {
	c.Provider = provider
	c.AppID = in.AppID
	if in.AppSecret != "" {
		c.AppSecret = in.AppSecret
	}
	if provider != "alipay" {
		return in.Mode == "" && in.PublicKey == "" && in.AppCert == "" && in.PlatformCert == "" && in.RootCert == "" && c.Valid()
	}
	if in.Mode != "" {
		c.Mode = in.Mode
	}
	switch c.Mode {
	case "certificate":
		if in.PublicKey != "" {
			return false
		}
		c.PublicKey = ""
		if in.AppCert != "" {
			c.AppCert = in.AppCert
		}
		if in.PlatformCert != "" {
			c.PlatformCert = in.PlatformCert
		}
		if in.RootCert != "" {
			c.RootCert = in.RootCert
		}
	case "", "publicKey":
		if in.AppCert != "" || in.PlatformCert != "" || in.RootCert != "" {
			return false
		}
		c.AppCert, c.PlatformCert, c.RootCert = "", "", ""
		if in.PublicKey != "" {
			c.PublicKey = in.PublicKey
		}
	default:
		return false
	}
	return c.Valid()
}
