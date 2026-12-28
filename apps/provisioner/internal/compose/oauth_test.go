package compose

import (
	"context"
	"strings"
	"supabase-manager/internal/contracts"
	"testing"
)

func TestOAuthMatchesRunningContainer(t *testing.T) {
	for _, name := range contracts.OAuthProviderNames {
		t.Run(name, func(t *testing.T) {
			providers := map[string]contracts.OAuthProviderConfig{name: {Enabled: true, ClientID: "id"}}
			secrets := map[string]string{"oauth." + name + ".secret": "key=1"}
			prefix := "GOTRUE_EXTERNAL_" + strings.ToUpper(name) + "_"
			lines := []string{prefix + "ENABLED=true", prefix + "CLIENT_ID=id", prefix + "SECRET=key=1"}
			if !oauthMatches(lines, providers, secrets) {
				t.Fatal("valid provider rejected")
			}
			for i := range lines {
				bad := append([]string(nil), lines...)
				bad[i] += "stale"
				if oauthMatches(bad, providers, secrets) {
					t.Fatal("missed drift", i)
				}
			}
			if oauthMatches(lines, nil, nil) {
				t.Fatal("unexpected provider")
			}
			if name == "x" && oauthMatches(append(lines, "GOTRUE_EXTERNAL_TWITTER_ENABLED=true"), providers, secrets) {
				t.Fatal("legacy provider unexpectedly active")
			}
		})
	}
	e := &sequenceExecutor{results: []executorResult{{output: []byte("abc")}, {output: []byte("sensitive")}}}
	if ok, err := NewRunner(e).AuthSettingsMatch(context.Background(), ProjectRef{Slug: "demo"}, contracts.AuthConfig{}, nil); ok || err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("inspect failure not sanitized")
	}
}

func TestCaptchaMatches(t *testing.T) {
	cfg := &contracts.CaptchaConfig{Provider: "turnstile", Enabled: true}
	env := []string{"GOTRUE_SECURITY_CAPTCHA_ENABLED=true", "GOTRUE_SECURITY_CAPTCHA_PROVIDER=turnstile", "GOTRUE_SECURITY_CAPTCHA_SECRET=old"}
	if !captchaMatches(env, cfg, map[string]string{"captcha.secret": "old"}) || captchaMatches(env, cfg, map[string]string{"captcha.secret": "new"}) || captchaMatches(env, nil, nil) {
		t.Fatal("CAPTCHA drift detection failed")
	}
}
