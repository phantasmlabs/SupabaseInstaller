package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var cloudflareVerify = &http.Client{
	Timeout:       8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func verifyLogin(ctx context.Context, client *http.Client, secret, hostname, token string) bool {
	if token == "" || len(token) > 2048 || secret == "" || hostname == "" {
		return false
	}
	form := url.Values{"secret": {secret}, "response": {token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://challenges.cloudflare.com/turnstile/v0/siteverify", strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	var result struct {
		Success  bool   `json:"success"`
		Hostname string `json:"hostname"`
		Action   string `json:"action"`
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 16385))
	return err == nil && len(body) <= 16384 && json.Unmarshal(body, &result) == nil && result.Success && result.Action == "login" && strings.EqualFold(result.Hostname, hostname)
}
