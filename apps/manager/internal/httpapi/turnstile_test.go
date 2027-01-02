package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type verifyTransport func(*http.Request) (*http.Response, error)

func (f verifyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVerifyLogin(t *testing.T) {
	const good = `{"success":true,"action":"login","hostname":"example.org"}`
	for _, tc := range []struct {
		body   string
		status int
		want   bool
	}{
		{good, 200, true}, {good, 500, false}, {"{}", 200, false}, {"invalid", 200, false},
		{strings.Replace(good, "true", "false", 1), 200, false},
		{strings.Replace(good, "login", "signup", 1), 200, false},
		{strings.Replace(good, "example.org", "localhost", 1), 200, false},
	} {
		c := &http.Client{Transport: verifyTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://challenges.cloudflare.com/turnstile/v0/siteverify" || r.Method != "POST" || r.PostFormValue("response") != "proof" || r.PostFormValue("secret") != "private" {
				t.Fatal("incorrect verification request")
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		if verifyLogin(context.Background(), c, "private", "example.org", "proof") != tc.want {
			t.Errorf("unexpected decision for %v", tc)
		}
	}
}

func TestTurnstileRejectsBeforeLogin(t *testing.T) {
	h := authHandlers{options: AuthOptions{TurnstileSiteKey: "public", TurnstileSecret: "private", TurnstileHost: "example.org"}}
	for _, token := range []string{"", strings.Repeat("a", 2049)} {
		req := httptest.NewRequest("POST", "/api/session", strings.NewReader(`{"turnstileToken":"`+token+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.login(w, req)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "TURNSTILE_FAILED") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}
