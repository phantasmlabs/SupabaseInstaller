package social

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/url"
	"sort"
	"strings"
	"time"
)

func keyBytes(value string) []byte {
	if len(value) > 16384 {
		return nil
	}
	if block, _ := pem.Decode([]byte(value)); block != nil {
		return block.Bytes
	}
	b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	return b
}

func (c Config) keys() (*rsa.PrivateKey, *rsa.PublicKey, certificateIDs) {
	der := keyBytes(c.AppSecret)
	priv, err := x509.ParsePKCS1PrivateKey(der)
	if err != nil {
		k, _ := x509.ParsePKCS8PrivateKey(der)
		priv, _ = k.(*rsa.PrivateKey)
	}
	if priv == nil || priv.N.BitLen() != 2048 {
		return nil, nil, certificateIDs{}
	}
	if c.Mode == "certificate" {
		pub, ids := c.certificates(priv)
		if pub == nil {
			return nil, nil, certificateIDs{}
		}
		return priv, pub, ids
	}
	key, _ := x509.ParsePKIXPublicKey(keyBytes(c.PublicKey))
	pub, _ := key.(*rsa.PublicKey)
	if pub == nil || pub.N.BitLen() != 2048 || pub.Equal(&priv.PublicKey) {
		return nil, nil, certificateIDs{}
	}
	return priv, pub, certificateIDs{}
}

func signingDigest(form url.Values) [32]byte {
	keys := make([]string, 0, len(form))
	for key := range form {
		if key != "sign" && form.Get(key) != "" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for i, key := range keys {
		keys[i] = key + "=" + form.Get(key)
	}
	return sha256.Sum256([]byte(strings.Join(keys, "&")))
}

func (g *Gateway) alipay(ctx context.Context, c Config, code string) string {
	priv, pub, ids := c.keys()
	if priv == nil || strings.ContainsAny(code, "&\r\n") {
		return ""
	}
	form := url.Values{"app_id": {c.AppID}, "method": {"alipay.system.oauth.token"}, "format": {"JSON"}, "charset": {"utf-8"}, "sign_type": {"RSA2"},
		"timestamp": {time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05")}, "version": {"1.0"}, "grant_type": {"authorization_code"}, "code": {code}}
	if ids.app != "" {
		form.Set("app_cert_sn", ids.app)
		form.Set("alipay_root_cert_sn", ids.roots)
	}
	digest := signingDigest(form)
	signature, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return ""
	}
	form.Set("sign", base64.StdEncoding.EncodeToString(signature))
	var result struct {
		CertSN  string          `json:"alipay_cert_sn"`
		Payload json.RawMessage `json:"alipay_system_oauth_token_response"`
		Sign    string          `json:"sign"`
	}
	if !g.post(ctx, "https://openapi.alipay.com/gateway.do", form, &result) {
		return ""
	}
	if ids.platform != "" && result.CertSN != ids.platform {
		return ""
	}
	sig, err := base64.StdEncoding.DecodeString(result.Sign)
	hash := sha256.Sum256(result.Payload)
	if err != nil || rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sig) != nil {
		return ""
	}
	var info struct {
		OpenID      string `json:"open_id"`
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(result.Payload, &info) != nil || info.AccessToken == "" || info.OpenID == "" {
		return ""
	}
	return c.AppID + ":" + info.OpenID
}
