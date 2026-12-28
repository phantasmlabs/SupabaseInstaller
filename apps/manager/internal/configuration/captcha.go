package configuration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// TestCaptcha verifies a one-use widget response without publishing a login or
// loading third-party scripts in the administrative dashboard.
func (o *Orchestrator) TestCaptcha(ctx context.Context, id string, revision int64, token string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, env, err := o.store.AppliedCaptcha(ctx, id, revision)
	if err != nil {
		return false, err
	}
	if c.SiteKey == "" || o.cipher == nil || strings.TrimSpace(token) == "" || len(token) > 16384 {
		return false, errors.New("Save the CAPTCHA keys and supply a fresh response token")
	}
	secret, err := o.cipher.Decrypt(id, "captcha.secret", env)
	if err != nil {
		return false, errors.New("CAPTCHA secret unavailable")
	}
	defer clear(secret)
	return verifyCaptcha(ctx, http.DefaultTransport, c, string(secret), token)
}

func verifyCaptcha(ctx context.Context, transport http.RoundTripper, c contracts.CaptchaConfig, secret, token string) (bool, error) {
	data := url.Values{"secret": {secret}, "response": {token}}
	var endpoint string
	switch c.Provider {
	case "turnstile":
		endpoint = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	case "hcaptcha":
		endpoint = "https://api.hcaptcha.com/siteverify"
		data.Set("sitekey", c.SiteKey)
	default:
		return false, errors.New("Unsupported CAPTCHA provider")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return false, errors.New("Cannot prepare CAPTCHA verification")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Never forward secrets to a redirect target.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return false, errors.New("CAPTCHA provider unavailable")
	}
	defer resp.Body.Close()
	var result struct {
		Success *bool `json:"success"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 16384)).Decode(&result) != nil || result.Success == nil {
		return false, errors.New("Invalid CAPTCHA provider response")
	}
	return *result.Success, nil
}
