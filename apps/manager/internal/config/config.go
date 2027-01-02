package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const minimumTokenLength = 32

type Config struct {
	TurnstileSiteKey, TurnstileSecret, TurnstileHost string
	AlertHeartbeat                                   bool
	ExpectExisting                                   bool
	RequireAdminMFA                                  bool
	Mode                                             string
	ListenAddr                                       string
	DatabasePath                                     string
	MasterEncryptionKey                              []byte
	ProvisionerURL                                   string
	ProvisionerToken                                 string
	WebDistPath                                      string
	PublicOrigin                                     string
	SecureCookies                                    bool
	PortRangeStart                                   int
	PortRangeEnd                                     int
	FunctionUploadSpoolDir                           string
	BackupSchedule                                   *BackupSchedule
}

func Load() (Config, error) {
	heartbeat := envOr("SBI_ALERT_HEARTBEAT", "0")
	if (heartbeat != "0" && heartbeat != "1") || (heartbeat == "1" && (os.Getenv("SBI_ALERT_WEBHOOK") == "" || os.Getenv("SBI_ALERT_SIGNING_KEY") == "")) {
		return Config{}, errors.New("SBI_ALERT_HEARTBEAT requires 0 or 1 and a configured signed webhook when enabled")
	}
	expectExisting := envOr("SBI_EXPECT_EXISTING_MANAGER", "0")
	if expectExisting != "0" && expectExisting != "1" {
		return Config{}, errors.New("SBI_EXPECT_EXISTING_MANAGER must be 0 or 1")
	}
	requireMFA := envOr("SBI_REQUIRE_ADMIN_MFA", "0")
	if requireMFA != "0" && requireMFA != "1" {
		return Config{}, errors.New("SBI_REQUIRE_ADMIN_MFA must be 0 or 1")
	}
	mode := envOr("MANAGER_MODE", "standalone")
	if mode != "standalone" && mode != "cluster" {
		return Config{}, errors.New("MANAGER_MODE must be standalone or cluster")
	}
	keyText := os.Getenv("MASTER_ENCRYPTION_KEY")
	if keyText == "" || isExampleSecret(keyText) {
		return Config{}, errors.New("MASTER_ENCRYPTION_KEY is required")
	}
	key, err := base64.StdEncoding.DecodeString(keyText)
	if err != nil || len(key) != 32 || bytes.Equal(key, make([]byte, 32)) {
		return Config{}, fmt.Errorf("MASTER_ENCRYPTION_KEY must be base64-encoded 32 bytes")
	}
	token := os.Getenv("PROVISIONER_TOKEN")
	if len(token) < minimumTokenLength || isExampleSecret(token) {
		return Config{}, fmt.Errorf("PROVISIONER_TOKEN must be at least %d bytes", minimumTokenLength)
	}

	portStart, err := envInt("PORT_RANGE_START", 8000)
	if err != nil {
		return Config{}, err
	}
	portEnd, err := envInt("PORT_RANGE_END", 8999)
	if err != nil || portEnd < portStart {
		return Config{}, fmt.Errorf("PORT_RANGE_END must be an integer greater than or equal to PORT_RANGE_START")
	}
	secureCookies, err := strconv.ParseBool(envOr("SECURE_COOKIES", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("SECURE_COOKIES must be true or false")
	}

	site, secret := strings.TrimSpace(os.Getenv("TURNSTILE_SITE_KEY")), strings.TrimSpace(os.Getenv("TURNSTILE_SECRET"))
	var host string
	if site != "" || secret != "" {
		origin, err := url.Parse(os.Getenv("PUBLIC_ORIGIN"))
		if site == "" || secret == "" || site == secret || err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || !secureCookies {
			return Config{}, errors.New("Turnstile requires distinct site and secret keys, HTTPS PUBLIC_ORIGIN and secure cookies")
		}
		host = origin.Hostname()
	}
	spoolDir := envOr("FUNCTION_UPLOAD_SPOOL_DIR", "/var/lib/supabase-manager/function-uploads")
	if !filepath.IsAbs(spoolDir) {
		return Config{}, errors.New("FUNCTION_UPLOAD_SPOOL_DIR must be an absolute path")
	}
	schedule, err := parseBackupSchedule(os.Getenv("MANAGER_BACKUP_SCHEDULE"))
	if err != nil {
		return Config{}, err
	}
	return Config{
		TurnstileSiteKey: site, TurnstileSecret: secret, TurnstileHost: host,
		AlertHeartbeat:         heartbeat == "1",
		ExpectExisting:         expectExisting == "1",
		RequireAdminMFA:        requireMFA == "1",
		BackupSchedule:         schedule,
		Mode:                   mode,
		ListenAddr:             envOr("MANAGER_LISTEN_ADDR", "0.0.0.0:8080"),
		DatabasePath:           envOr("MANAGER_DATABASE_PATH", "/var/lib/supabase-manager/manager.db"),
		MasterEncryptionKey:    key,
		ProvisionerURL:         envOr("PROVISIONER_URL", "http://provisioner:9090"),
		ProvisionerToken:       token,
		WebDistPath:            envOr("WEB_DIST_PATH", ""),
		PublicOrigin:           envOr("PUBLIC_ORIGIN", "http://localhost:8080"),
		SecureCookies:          secureCookies,
		PortRangeStart:         portStart,
		PortRangeEnd:           portEnd,
		FunctionUploadSpoolDir: spoolDir,
	}, nil
}

func isExampleSecret(value string) bool {
	for _, marker := range []string{"replace-with", "change-me", "example", "your-"} {
		if strings.Contains(strings.ToLower(value), marker) {
			return true
		}
	}
	return value == strings.Repeat("0", len(value)) || value == strings.Repeat("A", len(value))
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func envInt(name string, fallback int) (int, error) {
	text := os.Getenv(name)
	if text == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(text)
	if err != nil || value < 1 || value > 65535 {
		return 0, fmt.Errorf("%s must be a valid TCP port", name)
	}
	return value, nil
}
