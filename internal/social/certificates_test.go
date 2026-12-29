package social

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net/http"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestAlipayCertificates(t *testing.T) {
	key := func() *rsa.PrivateKey {
		k, e := rsa.GenerateKey(rand.Reader, 2048)
		if e != nil {
			t.Fatal(e)
		}
		return k
	}
	ca, app, platform := key(), key(), key()
	issue := func(n int64, k *rsa.PrivateKey, parent *x509.Certificate, until time.Time) (*x509.Certificate, string) {
		cert := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: "Test", Organization: []string{"Example"}, Country: []string{"CN"}}, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: until, IsCA: parent == nil, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature}
		if parent == nil {
			parent = cert
			cert.KeyUsage |= x509.KeyUsageCertSign
		}
		der, e := x509.CreateCertificate(rand.Reader, cert, parent, &k.PublicKey, ca)
		if e != nil {
			t.Fatal(e)
		}
		parsed, e := x509.ParseCertificate(der)
		if e != nil {
			t.Fatal(e)
		}
		return parsed, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	until := time.Now().Add(time.Hour)
	root, roots := issue(1, ca, nil, until)
	application, appPEM := issue(2, app, root, until)
	platformCert, platformPEM := issue(3, platform, root, until)
	input := contracts.SocialCredentials{AppID: "1234567890123456", Mode: "certificate", AppSecret: base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(app)), AppCert: appPEM, PlatformCert: platformPEM, RootCert: roots}
	var c Config
	if !c.Apply("alipay", input) {
		t.Fatal("valid certificates rejected")
	}
	g := New(nil, nil)
	responseSN := certSN(platformCert)
	profileSN := responseSN
	g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.PostFormValue("app_cert_sn") != certSN(application) || r.PostFormValue("alipay_root_cert_sn") != certSN(root) {
			t.Fatal("wrong certificate IDs")
		}
		sig, _ := base64.StdEncoding.DecodeString(r.PostFormValue("sign"))
		digest := signingDigest(r.PostForm)
		if rsa.VerifyPKCS1v15(&app.PublicKey, crypto.SHA256, digest[:], sig) != nil {
			t.Fatal("certificate fields not signed")
		}
		payload := `{"access_token":"mock","open_id":"alice"}`
		field, sn := "alipay_system_oauth_token_response", responseSN
		if r.PostFormValue("method") == "alipay.user.info.share" {
			field, sn = "alipay_user_info_share_response", profileSN
			payload = `{"code":"10000","open_id":"alice","nick_name":"Alice","avatar":"https://example.test/a.jpg"}`
		}
		hash := sha256.Sum256([]byte(payload))
		signed, e := rsa.SignPKCS1v15(rand.Reader, platform, crypto.SHA256, hash[:])
		if e != nil {
			t.Fatal(e)
		}
		return mockJSON(`{"` + field + `":` + payload + `,"sign":"` + base64.StdEncoding.EncodeToString(signed) + `","alipay_cert_sn":"` + sn + `"}`), nil
	})
	if got := g.exchange(context.Background(), c, "test"); got.Subject != input.AppID+":alice" || got.Name != "Alice" {
		t.Fatal("certificate exchange failed")
	}
	profileSN = "wrong"
	if got := g.exchange(context.Background(), c, "test"); got.Subject != input.AppID+":alice" || got.Name != "" {
		t.Fatal("unrecognized profile certificate accepted or login lost")
	}
	responseSN = "wrong"
	if g.exchange(context.Background(), c, "test").Subject != "" {
		t.Fatal("unrecognized certificate accepted")
	}
	_, expired := issue(4, platform, root, time.Now().Add(-time.Hour))
	bad := c
	bad.PlatformCert = expired
	if bad.Valid() {
		t.Fatal("expired certificate accepted")
	}
	bad = c
	bad.AppCert = platformPEM
	if bad.Valid() {
		t.Fatal("mismatched app key accepted")
	}
	bad = c
	bad.RootCert = platformPEM
	if bad.Valid() {
		t.Fatal("invalid trust anchor accepted")
	}
}
