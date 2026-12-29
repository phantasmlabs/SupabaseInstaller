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

func (g *Gateway) alipay(ctx context.Context, c Config, code string) platformToken {
	if strings.ContainsAny(code, "&\r\n") {
		return platformToken{}
	}
	form := url.Values{"method": {"alipay.system.oauth.token"}, "grant_type": {"authorization_code"}, "code": {code}}
	var info struct {
		OpenID      string `json:"open_id"`
		UserID      string `json:"user_id"`
		AccessToken string `json:"access_token"`
	}
	if !g.alipayCall(ctx, c, form, &info) {
		return platformToken{}
	}
	return platformToken{id: info.OpenID, access: info.AccessToken, alipayUID: info.UserID}
}

func (g *Gateway) alipayProfile(ctx context.Context, c Config, token platformToken) (profile, string) {
	form := url.Values{"method": {"alipay.user.info.share"}, "auth_token": {token.access}}
	var info struct {
		Code    string `json:"code"`
		OpenID  string `json:"open_id"`
		UserID  string `json:"user_id"`
		Name    string `json:"nick_name"`
		Picture string `json:"avatar"`
	}
	if strings.ContainsAny(token.access, "&\r\n") || !g.alipayCall(ctx, c, form, &info) || info.Code != "10000" {
		return profile{}, "unavailable"
	}
	// Older profile responses only contain user_id. Compare it to the
	// signed token response, never use it as a substitute for the subject.
	if info.OpenID != "" {
		if info.OpenID != token.id {
			return profile{}, "identity_mismatch"
		}
	} else if info.UserID == "" || info.UserID != token.alipayUID {
		return profile{}, "identity_mismatch"
	}
	return profile{info.Name, info.Picture}, ""
}

func (g *Gateway) alipayCall(ctx context.Context, c Config, form url.Values, out any) bool {
	priv, pub, ids := c.keys()
	if priv == nil {
		return false
	}
	form.Set("app_id", c.AppID)
	form.Set("format", "JSON")
	form.Set("charset", "utf-8")
	form.Set("sign_type", "RSA2")
	form.Set("timestamp", time.Now().In(time.FixedZone("CST", 8*3600)).Format(time.DateTime))
	form.Set("version", "1.0")
	if ids.app != "" {
		form.Set("app_cert_sn", ids.app)
		form.Set("alipay_root_cert_sn", ids.roots)
	}
	digest := signingDigest(form)
	signature, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return false
	}
	form.Set("sign", base64.StdEncoding.EncodeToString(signature))
	var result struct {
		CertSN  string          `json:"alipay_cert_sn"`
		Token   json.RawMessage `json:"alipay_system_oauth_token_response"`
		Profile json.RawMessage `json:"alipay_user_info_share_response"`
		Sign    string          `json:"sign"`
	}
	if !g.post(ctx, "https://openapi.alipay.com/gateway.do", form, &result) {
		return false
	}
	if ids.platform != "" && result.CertSN != ids.platform {
		return false
	}
	payload := result.Token
	if form.Get("method") == "alipay.user.info.share" {
		payload = result.Profile
	}
	sig, err := base64.StdEncoding.DecodeString(result.Sign)
	hash := sha256.Sum256(payload)
	if err != nil || rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sig) != nil {
		return false
	}
	return json.Unmarshal(payload, out) == nil
}
