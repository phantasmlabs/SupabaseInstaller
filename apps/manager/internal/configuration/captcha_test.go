package configuration

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

type captchaTransport func(*http.Request) (*http.Response, error)

func (f captchaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCaptchaVerification(t *testing.T) {
	for provider, host := range map[string]string{"turnstile": "challenges.cloudflare.com", "hcaptcha": "api.hcaptcha.com"} {
		c := contracts.CaptchaConfig{Provider: provider, SiteKey: "public"}
		for _, status := range []int{200, 307, 500} {
			transport := captchaTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "POST" || r.URL.Host != host || r.URL.Scheme != "https" || r.URL.RawQuery != "" || r.FormValue("secret") != "private" || r.FormValue("response") != "token" || provider == "hcaptcha" && r.FormValue("sitekey") != "public" {
					t.Fatal("unexpected verification request")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"success":true}`))}, nil
			})
			ok, err := verifyCaptcha(context.Background(), transport, c, "private", "token")
			if ok != (status == 200) || (err == nil) != ok {
				t.Fatal(provider, status, err)
			}
		}
	}
}
