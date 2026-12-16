package social

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSocialLogsExcludeRedirectAndCredentials(t *testing.T) {
	var buf bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(before)
	rec := httptest.NewRecorder()
	rec.Header().Set("Location", "https://private-host.example.test/callback?code=private-code&state=private-state&error=private-error")
	rec.Header().Set("Authorization", "Bearer private-token")
	w := eventWriter{ResponseWriter: rec, status: 302}
	w.finish("wechat", "/callback", time.Now())
	if strings.Contains(buf.String(), "private-") || !strings.Contains(buf.String(), "wechat") {
		t.Fatal("unsafe callback log")
	}
}

func TestGrantScopeSeparatesConfigurations(t *testing.T) {
	base := Config{ClientID: "c", Provider: "wechat", Base: "https://login.example.test/wechat/p", Redirect: "https://app.example.test/callback", Generation: "v1"}
	original := grantScope("p", base, "/token")
	if original == grantScope("other", base, "/token") || original == grantScope("p", base, "/userinfo") {
		t.Fatal("project or stage crossed")
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.ClientID = "new" }, func(c *Config) { c.Provider = "weibo" }, func(c *Config) { c.Generation = "v2" },
		func(c *Config) { c.Redirect += "/changed" }, func(c *Config) { c.Base += "/changed" },
	} {
		other := base
		change(&other)
		if original == grantScope("p", other, "/token") {
			t.Fatal("grant crossed config boundary")
		}
	}
}
