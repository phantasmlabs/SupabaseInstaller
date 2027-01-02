package config

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestLoadRejectsMissingManagerSecrets(t *testing.T) {
	t.Setenv("MASTER_ENCRYPTION_KEY", "")
	t.Setenv("PROVISIONER_TOKEN", "")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "MASTER_ENCRYPTION_KEY") {
		t.Fatalf("Load() error = %v, want MASTER_ENCRYPTION_KEY validation", err)
	}
}

func TestUpgradeSwitchesAreExplicit(t *testing.T) {
	t.Setenv("MASTER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv("PROVISIONER_TOKEN", strings.Repeat("a", 32))
	t.Setenv("SBI_ALERT_WEBHOOK", "")
	t.Setenv("SBI_ALERT_SIGNING_KEY", "")
	keys := []string{"SBI_EXPECT_EXISTING_MANAGER", "SBI_REQUIRE_ADMIN_MFA", "SBI_ALERT_HEARTBEAT"}
	for _, name := range keys {
		t.Setenv(name, "")
	}
	cfg, err := Load()
	if err != nil || cfg.ExpectExisting || cfg.RequireAdminMFA || cfg.AlertHeartbeat {
		t.Fatal("unexpected defaults", err)
	}
	for _, name := range keys {
		t.Setenv(name, "true")
		if _, err := Load(); err == nil {
			t.Fatalf("ambiguous %s accepted", name)
		}
		t.Setenv(name, "1")
	}
	if _, err := Load(); err == nil {
		t.Fatal("accepted unsigned heartbeat")
	}
	t.Setenv("SBI_ALERT_WEBHOOK", "https://monitor.example.test")
	t.Setenv("SBI_ALERT_SIGNING_KEY", strings.Repeat("b", 32))
	cfg, err = Load()
	if err != nil || !cfg.ExpectExisting || !cfg.RequireAdminMFA || !cfg.AlertHeartbeat {
		t.Fatal("explicit switches unavailable", err)
	}
}

func TestLoadReturnsValidatedManagerConfiguration(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	t.Setenv("MASTER_ENCRYPTION_KEY", key)
	t.Setenv("PROVISIONER_TOKEN", strings.Repeat("a", 32))
	t.Setenv("MANAGER_LISTEN_ADDR", "127.0.0.1:8181")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:8181" {
		t.Fatalf("ListenAddr = %q, want 127.0.0.1:8181", cfg.ListenAddr)
	}
	if len(cfg.MasterEncryptionKey) != 32 {
		t.Fatalf("MasterEncryptionKey length = %d, want 32", len(cfg.MasterEncryptionKey))
	}
	if cfg.FunctionUploadSpoolDir != "/var/lib/supabase-manager/function-uploads" {
		t.Fatalf("FunctionUploadSpoolDir = %q", cfg.FunctionUploadSpoolDir)
	}
}

func TestLoadRejectsPublishedExampleSecrets(t *testing.T) {
	t.Setenv("MASTER_ENCRYPTION_KEY", "replace-with-output-of-openssl-rand-base64-32")
	t.Setenv("PROVISIONER_TOKEN", "replace-with-output-of-openssl-rand-hex-32")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted example secrets")
	}
}

func TestLoadRejectsPublishedZeroMasterKey(t *testing.T) {
	t.Setenv("MASTER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("PROVISIONER_TOKEN", strings.Repeat("b", 32))
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted the published all-zero master key")
	}
}

func TestManagerMode(t *testing.T) {
	t.Setenv("MASTER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv("PROVISIONER_TOKEN", strings.Repeat("b", 32))
	for input, want := range map[string]string{"": "standalone", "standalone": "standalone", "cluster": "cluster", "ha": "", "Cluster": "", " cluster": ""} {
		t.Setenv("MANAGER_MODE", input)
		got, err := Load()
		if got.Mode != want || (err != nil) != (want == "") {
			t.Errorf("mode %q: got %q, error %v", input, got.Mode, err)
		}
	}
}

func TestTurnstileLoginConfig(t *testing.T) {
	t.Setenv("MASTER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv("PROVISIONER_TOKEN", strings.Repeat("a", 32))
	t.Setenv("TURNSTILE_SITE_KEY", "public")
	t.Setenv("TURNSTILE_SECRET", "")
	t.Setenv("PUBLIC_ORIGIN", "https://example.org")
	t.Setenv("SECURE_COOKIES", "true")
	if _, err := Load(); err == nil {
		t.Fatal("accepted incomplete configuration")
	}
	t.Setenv("TURNSTILE_SECRET", "private")
	cfg, err := Load()
	if err != nil || cfg.TurnstileHost != "example.org" {
		t.Fatal("expected exact origin host", err)
	}
}
