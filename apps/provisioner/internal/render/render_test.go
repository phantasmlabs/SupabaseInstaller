package render

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	provisionersecrets "supabase-manager/apps/provisioner/internal/secrets"
	"supabase-manager/internal/contracts"
)

func TestWriteRepresentativeRenderFiles(t *testing.T) {
	root := os.Getenv("RENDER_OUTPUT")
	if root == "" {
		root = t.TempDir()
	}
	t.Logf("representative runtime root: %s", root)
	cases := []struct {
		name     string
		services func(*contracts.ProjectConfiguration)
	}{
		{name: "lightweight", services: func(c *contracts.ProjectConfiguration) {}},
		{name: "standard", services: func(c *contracts.ProjectConfiguration) {
			c.Services.Realtime = true
			c.Services.Storage = true
			c.Services.Imgproxy = true
			c.Services.Functions = true
			c.Services.Supavisor = true
		}},
		{name: "full", services: func(c *contracts.ProjectConfiguration) {
			c.Services.Realtime = true
			c.Services.Storage = true
			c.Services.Imgproxy = true
			c.Services.Functions = true
			c.Services.Supavisor = true
			c.Services.Logs = true
			c.Services.Vector = true
		}},
	}
	for _, tc := range cases {
		cfg := testConfiguration()
		tc.services(&cfg)
		out, err := Project(Input{Slug: tc.name, APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{"logs.publicAccessToken": "public", "logs.privateAccessToken": "private"}})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, tc.name)
		if err := os.MkdirAll(filepath.Join(dir, "volumes"), 0o700); err != nil {
			t.Fatal(err)
		}
		current := filepath.Join(dir, ".manager-runtime", "current")
		if err := os.MkdirAll(current, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{"docker-compose.yml": out.Compose, ".env": out.Env, ".env.functions": out.FunctionsEnv} {
			if err := os.WriteFile(filepath.Join(current, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRenderUsesConfiguredStudioCredentials(t *testing.T) {
	cfg := testConfiguration()
	cfg.General.StudioUsername = "studio-admin"
	out, err := Project(Input{
		Slug: "studio-creds", APIPort: 18001, Configuration: cfg,
		Secrets: provisionersecrets.ProjectSecrets{DashboardPassword: "studio-password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "DASHBOARD_USERNAME=studio-admin\n") {
		t.Fatalf("rendered env missing configured studio username: %s", out.Env)
	}
	if !strings.Contains(out.Env, "DASHBOARD_PASSWORD=studio-password\n") {
		t.Fatalf("rendered env missing configured studio password: %s", out.Env)
	}
}

func TestRenderUsesConfiguredStudioProjectName(t *testing.T) {
	cfg := testConfiguration()
	out, err := Project(Input{
		ProjectName: "Analytics Platform", Slug: "analytics", APIPort: 18001,
		Configuration: cfg,
		Secrets:       provisionersecrets.ProjectSecrets{DashboardPassword: "studio-password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "STUDIO_DEFAULT_PROJECT=Analytics Platform\n") {
		t.Fatalf("rendered env missing configured Studio project name: %s", out.Env)
	}
}

func TestRenderUsesServerDefaultStudioName(t *testing.T) {
	cfg := testConfiguration()
	out, err := Project(Input{Slug: "default-studio", APIPort: 18001, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "STUDIO_DEFAULT_PROJECT=Default Server\n") {
		t.Fatalf("rendered env missing server-default Studio name: %s", out.Env)
	}
}

func TestRepresentativeComposeConfig(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name      string
		configure func(*contracts.ProjectConfiguration)
		secrets   map[string]string
	}{
		{"lightweight", func(*contracts.ProjectConfiguration) {}, nil},
		{"standard", func(c *contracts.ProjectConfiguration) {
			c.Services.Realtime = true
			c.Services.Storage = true
			c.Services.Imgproxy = true
			c.Services.Functions = true
			c.Services.Supavisor = true
		}, nil},
		{"full", func(c *contracts.ProjectConfiguration) {
			c.Services.Realtime = true
			c.Services.Storage = true
			c.Services.Imgproxy = true
			c.Services.Functions = true
			c.Services.Supavisor = true
			c.Services.Logs = true
			c.Services.Vector = true
		}, map[string]string{"logs.publicAccessToken": "public", "logs.privateAccessToken": "private"}},
	}
	for _, tc := range cases {
		cfg := testConfiguration()
		tc.configure(&cfg)
		out, err := Project(Input{Slug: tc.name, APIPort: 18001, Configuration: cfg, RuntimeSecrets: tc.secrets})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, tc.name)
		current := filepath.Join(dir, ".manager-runtime", "current")
		if err := os.MkdirAll(current, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{"docker-compose.yml": out.Compose, ".env": out.Env, ".env.functions": out.FunctionsEnv} {
			if err := os.WriteFile(filepath.Join(current, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		command := exec.Command("docker", "compose", "--file", filepath.Join(current, "docker-compose.yml"), "--env-file", filepath.Join(current, ".env"), "--project-directory", dir, "config", "--quiet")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("%s compose config: %v\n%s", tc.name, err, output)
		}
	}
}

const testCompose = `
name: supabase
services:
  db:
    image: supabase/postgres:17.6.1.136
  auth:
    image: supabase/gotrue:v2.177.0
    depends_on:
      db:
        condition: service_healthy
  rest:
    image: postgrest/postgrest:v13.0.4
  meta:
    image: supabase/postgres-meta:v0.91.0
  studio:
    image: supabase/studio:2026.04.27-sha-5f60601
    depends_on:
      meta:
        condition: service_healthy
      analytics:
        condition: service_healthy
  envoy:
    image: envoyproxy/envoy:v1.35.3
  realtime:
    image: supabase/realtime:v2.44.0
  storage:
    image: supabase/storage-api:v1.25.7
  analytics:
    image: supabase/logflare:1.22.4
`

func init() {
	testTemplateCompose = []byte(testCompose)
	testTemplateFiles = map[string][]byte{}
	root := filepath.Join("..", "..", "..", "..", "tests", "testdata", "runtime", "files")
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		testTemplateFiles[filepath.ToSlash(relative)] = data
		return nil
	})
	testTemplateEnv = testTemplateFiles[".env.example"]
}

func testConfiguration() contracts.ProjectConfiguration {
	return contracts.ProjectConfiguration{
		Revision:  1,
		General:   contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"},
		Services:  contracts.Services{Database: true, Gateway: true, Auth: true, REST: true, Studio: true, PostgresMeta: true},
		Auth:      contracts.AuthConfig{Enabled: true, JWTExpiry: 3600, Email: contracts.EmailAuthConfig{Enabled: true, AllowSignup: true}},
		Database:  contracts.DatabaseConfig{Version: "17"},
		Functions: contracts.FunctionsConfig{DefaultJWTVerification: true},
		Pooler:    contracts.PoolerConfig{SessionPort: 6544, TransactionPort: 6543, PoolSize: 20, MaxClientConnections: 100},
	}
}

func TestRenderCustomAuthAndSMTP(t *testing.T) {
	cfg := testConfiguration()
	cfg.Auth.Email.ConfirmEmail = true
	cfg.Auth.SMTP = contracts.SMTPConfig{Enabled: true, Host: "smtp.example.com", Port: 587, Username: "mailer", SenderEmail: "noreply@example.com", SenderName: "Example"}
	cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"google": {Enabled: true, ClientID: "google-client", SecretSet: true}}
	out, err := Project(Input{Slug: "bee", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{"smtp.password": "smtp-secret", "oauth.google.secret": "oauth-secret"}, TemplateCompose: []byte(testCompose)})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"ENABLE_EMAIL_AUTOCONFIRM=false", "SMTP_HOST=smtp.example.com", "SMTP_PORT=587", "GOOGLE_ENABLED=true", "GOOGLE_CLIENT_ID=google-client", "GOOGLE_SECRET=oauth-secret"} {
		if !strings.Contains(out.Env, line) {
			t.Errorf("missing %q", line)
		}
	}
	if !strings.Contains(out.Compose, "GOTRUE_EXTERNAL_GOOGLE_ENABLED") {
		t.Fatal("Google mapping missing from Auth service")
	}
}

func TestRenderUsesDerivedProjectDomainForSiteURL(t *testing.T) {
	cfg := testConfiguration()
	cfg.General.Domain = "bee.beegame.studio"
	cfg.General.SiteURL = "https://beegame.studio"

	out, err := Project(Input{Slug: "bee", APIPort: 18001, Configuration: cfg, TemplateCompose: []byte(testCompose)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "SITE_URL=https://bee.beegame.studio") {
		t.Fatalf("runtime SITE_URL does not use the project address:\n%s", out.Env)
	}
}

func TestRenderUsesExplicitAuthSiteURL(t *testing.T) {
	cfg := testConfiguration()
	cfg.General.Domain = "bee.beegame.studio"
	cfg.General.AuthSiteURL = "https://app.example.com"
	cfg.Auth.JWTExpiry = 0

	out, err := Project(Input{Slug: "bee", APIPort: 18001, Configuration: cfg, TemplateCompose: []byte(testCompose)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "SITE_URL=https://app.example.com") {
		t.Fatalf("runtime SITE_URL does not use explicit auth site URL:\n%s", out.Env)
	}
	if !strings.Contains(out.Env, "JWT_EXPIRY=3600") {
		t.Fatalf("runtime JWT expiry did not use compatibility default:\n%s", out.Env)
	}
	if !strings.Contains(out.Env, "API_EXTERNAL_URL=https://bee.beegame.studio/auth/v1") {
		t.Fatalf("runtime API_EXTERNAL_URL must use project domain:\n%s", out.Env)
	}
}

func TestRenderUsesDomainFallbackForEmptyAuthSiteURL(t *testing.T) {
	cfg := testConfiguration()
	cfg.General.Domain = "bee.beegame.studio"

	out, err := Project(Input{Slug: "bee", APIPort: 18001, Configuration: cfg, TemplateCompose: []byte(testCompose)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "SITE_URL=https://bee.beegame.studio") {
		t.Fatalf("runtime SITE_URL does not use domain fallback:\n%s", out.Env)
	}
}

func TestRenderMailerTemplatesAndNotifications(t *testing.T) {
	cfg := testConfiguration()
	cfg.Auth.Mailer.Templates.Confirmation = contracts.EmailTemplateConfig{
		Subject: "Welcome {{ .Email }}",
		Body:    "<h1>Welcome {{ .Email }}</h1>",
	}
	cfg.Auth.Mailer.Notifications.PasswordChanged = contracts.EmailNotificationConfig{
		Enabled: true,
		Template: contracts.EmailTemplateConfig{
			Subject: "Password changed",
			Body:    "<p>Password changed</p>",
		},
	}
	out, err := Project(Input{Slug: "mailer", APIPort: 18001, Configuration: cfg, TemplateCompose: []byte(testCompose)})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"MAILER_SUBJECT_CONFIRMATION=Welcome {{ .Email }}",
		"MAILER_TEMPLATE_CONFIRMATION=http://auth-templates:8080/confirmation.html",
		"MAILER_NOTIFICATIONS_PASSWORD_CHANGED_ENABLED=true",
		"MAILER_SUBJECT_PASSWORD_CHANGED_NOTIFICATION=Password changed",
		"MAILER_TEMPLATE_PASSWORD_CHANGED_NOTIFICATION=http://auth-templates:8080/password_changed_notification.html",
		"GOTRUE_MAILER_SUBJECTS_CONFIRMATION: ${MAILER_SUBJECT_CONFIRMATION}",
		"GOTRUE_MAILER_TEMPLATES_CONFIRMATION: ${MAILER_TEMPLATE_CONFIRMATION}",
		"GOTRUE_MAILER_NOTIFICATIONS_PASSWORD_CHANGED_ENABLED: ${MAILER_NOTIFICATIONS_PASSWORD_CHANGED_ENABLED}",
		"GOTRUE_MAILER_SUBJECTS_PASSWORD_CHANGED_NOTIFICATION: ${MAILER_SUBJECT_PASSWORD_CHANGED_NOTIFICATION}",
		"GOTRUE_MAILER_TEMPLATES_PASSWORD_CHANGED_NOTIFICATION: ${MAILER_TEMPLATE_PASSWORD_CHANGED_NOTIFICATION}",
	} {
		if !strings.Contains(out.Env, line) && !strings.Contains(out.Compose, line) {
			t.Errorf("missing %q", line)
		}
	}
	if got := string(out.MailerTemplates["confirmation.html"]); got != "<h1>Welcome {{ .Email }}</h1>" {
		t.Fatalf("confirmation template = %q", got)
	}
}

func TestRenderAuthRateLimitsAndMFA(t *testing.T) {
	cfg := testConfiguration()
	cfg.Auth.RateLimits = contracts.RateLimitConfig{EmailSent: 45, SMSSent: 25, TokenRefresh: 150, TokenVerification: 20, AnonymousUsers: 10, SignupsAndSignins: 15}
	cfg.Auth.MFA = contracts.MFAConfig{TOTPEnrollEnabled: true, TOTPVerifyEnabled: true, PhoneEnrollEnabled: true, PhoneVerifyEnabled: true, MaxEnrolledFactors: 4, PhoneOTPLength: 8}
	out, err := Project(Input{Slug: "auth-limits", APIPort: 18001, Configuration: cfg, TemplateCompose: []byte(testCompose)})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"RATE_LIMIT_EMAIL_SENT=45", "RATE_LIMIT_SMS_SENT=25", "RATE_LIMIT_TOKEN_REFRESH=150", "RATE_LIMIT_VERIFY=20", "RATE_LIMIT_ANONYMOUS_USERS=10", "RATE_LIMIT_OTP=15",
		"MFA_TOTP_ENROLL_ENABLED=true", "MFA_TOTP_VERIFY_ENABLED=true", "MFA_PHONE_ENROLL_ENABLED=true", "MFA_PHONE_VERIFY_ENABLED=true", "MFA_MAX_ENROLLED_FACTORS=4", "MFA_PHONE_OTP_LENGTH=8",
	} {
		if !strings.Contains(out.Env, line) {
			t.Errorf("missing %q from env", line)
		}
	}
	for _, line := range []string{
		"GOTRUE_RATE_LIMIT_EMAIL_SENT: ${RATE_LIMIT_EMAIL_SENT}", "GOTRUE_RATE_LIMIT_SMS_SENT: ${RATE_LIMIT_SMS_SENT}", "GOTRUE_RATE_LIMIT_TOKEN_REFRESH: ${RATE_LIMIT_TOKEN_REFRESH}", "GOTRUE_RATE_LIMIT_VERIFY: ${RATE_LIMIT_VERIFY}", "GOTRUE_RATE_LIMIT_ANONYMOUS_USERS: ${RATE_LIMIT_ANONYMOUS_USERS}", "GOTRUE_RATE_LIMIT_OTP: ${RATE_LIMIT_OTP}",
		"GOTRUE_MFA_TOTP_ENROLL_ENABLED: ${MFA_TOTP_ENROLL_ENABLED}", "GOTRUE_MFA_TOTP_VERIFY_ENABLED: ${MFA_TOTP_VERIFY_ENABLED}", "GOTRUE_MFA_PHONE_ENROLL_ENABLED: ${MFA_PHONE_ENROLL_ENABLED}", "GOTRUE_MFA_PHONE_VERIFY_ENABLED: ${MFA_PHONE_VERIFY_ENABLED}", "GOTRUE_MFA_MAX_ENROLLED_FACTORS: ${MFA_MAX_ENROLLED_FACTORS}", "GOTRUE_MFA_PHONE_OTP_LENGTH: ${MFA_PHONE_OTP_LENGTH}",
	} {
		if !strings.Contains(out.Compose, line) {
			t.Errorf("missing %q from compose", line)
		}
	}
}

func TestRenderFunctionsSecretsStayInFunctionsEnv(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Functions = true
	cfg.Functions.Variables = []contracts.FunctionVariable{{Name: "STRIPE_KEY", ValueSet: true}}
	out, err := Project(Input{Slug: "bee", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{"functions.STRIPE_KEY": "stripe-secret"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.FunctionsEnv, "STRIPE_KEY=stripe-secret") || strings.Contains(out.Env, "stripe-secret") || strings.Contains(out.Compose, "stripe-secret") {
		t.Fatal("function secret leaked outside .env.functions")
	}
}

func TestRenderFunctionsAllowsMultilineEnvironmentValues(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Functions = true
	cfg.Functions.Variables = []contracts.FunctionVariable{
		{Name: "APNS_PRIVATE_KEY", ValueSet: true},
		{Name: "CRLF_VALUE", ValueSet: true},
	}
	out, err := Project(Input{
		Slug:          "multiline-functions",
		APIPort:       18001,
		Configuration: cfg,
		RuntimeSecrets: map[string]string{
			"functions.APNS_PRIVATE_KEY": "-----BEGIN PRIVATE KEY-----\nkey-material\n-----END PRIVATE KEY-----",
			"functions.CRLF_VALUE":       "first\r\nsecond",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`APNS_PRIVATE_KEY="-----BEGIN PRIVATE KEY-----\nkey-material\n-----END PRIVATE KEY-----"`,
		`CRLF_VALUE="first\r\nsecond"`,
	} {
		if !strings.Contains(out.FunctionsEnv, want) {
			t.Fatalf("functions env missing safely escaped multiline value %q:\n%s", want, out.FunctionsEnv)
		}
	}
}

func TestRenderFunctionsRejectsUnsafeControlCharacters(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Functions = true
	cfg.Functions.Variables = []contracts.FunctionVariable{{Name: "APNS_PRIVATE_KEY", ValueSet: true}}
	_, err := Project(Input{
		Slug:          "unsafe-functions",
		APIPort:       18001,
		Configuration: cfg,
		RuntimeSecrets: map[string]string{
			"functions.APNS_PRIVATE_KEY": "before\x00after",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "environment.APNS_PRIVATE_KEY: contains unsupported control character") {
		t.Fatalf("expected unsafe control-character rejection, got %v", err)
	}
}

func TestRenderFullMergesOfficialLogsOverlay(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Realtime = true
	cfg.Services.Storage = true
	cfg.Services.Imgproxy = true
	cfg.Services.Functions = true
	cfg.Services.Supavisor = true
	cfg.Services.Logs = true
	cfg.Services.Vector = true
	out, err := Project(Input{Slug: "full", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{"logs.publicAccessToken": "public", "logs.privateAccessToken": "private"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"analytics", "vector", "realtime", "storage", "functions", "supavisor"} {
		if !strings.Contains(out.Compose, "  "+service+":") {
			t.Errorf("full output missing %s", service)
		}
	}
}

func TestRenderFunctionsWiresPrivateEnvFile(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Functions = true
	cfg.Functions.Variables = []contracts.FunctionVariable{{Name: "STRIPE_KEY", ValueSet: true}}
	out, err := Project(Input{Slug: "functions", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{"functions.STRIPE_KEY": "secret"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Compose, "env_file:") || !strings.Contains(out.Compose, "./.manager-runtime/current/.env.functions") {
		t.Fatal("functions service is not wired to .env.functions")
	}
	if strings.Contains(out.Env, "STRIPE_KEY=secret") || !strings.Contains(out.FunctionsEnv, "STRIPE_KEY=secret") {
		t.Fatal("function secret placement is incorrect")
	}
}

func TestRenderFunctionsWiresPrivateEventCollector(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Functions = true
	out, err := Project(Input{ProjectID: "project-123", Slug: "functions", APIPort: 18001, Configuration: cfg, ProvisionerImageRef: "registry.example/provisioner:release-42"})
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(out.Compose), &document); err != nil {
		t.Fatal(err)
	}
	collector := document.Services["function-log-collector"]
	if collector == nil {
		t.Fatal("function-log-collector is missing")
	}
	if collector["image"] != "registry.example/provisioner:release-42" {
		t.Fatalf("collector image = %#v", collector["image"])
	}
	if collector["pull_policy"] != "never" {
		t.Fatalf("collector pull_policy = %#v, want never", collector["pull_policy"])
	}
	if _, exists := document.Services["db"]["pull_policy"]; exists {
		t.Fatal("collector pull policy leaked into official services")
	}
	if _, exists := collector["ports"]; exists {
		t.Fatal("collector must not publish a host port")
	}
	wantFragments := []string{
		"PROVISIONER_MODE: function-log-collector",
		"FUNCTION_LOG_PROJECT_ID: project-123",
		"FUNCTION_LOG_DATABASE_PATH: /var/lib/function-logs/function-logs.db",
		"FUNCTION_LOG_FUNCTIONS_ROOT: /srv/functions",
		"FUNCTION_LOG_PROJECT_ENV: /srv/runtime/.env",
		"FUNCTION_LOG_FUNCTIONS_ENV: /srv/runtime/.env.functions",
		"FUNCTION_LOG_LISTEN_ADDR: 0.0.0.0:8081",
		"./.manager-runtime/function-logs:/var/lib/function-logs",
		"./volumes/functions:/srv/functions:ro",
		"./.manager-runtime/current:/srv/runtime:ro",
		"./.manager-runtime/current/function-logs/event-worker:/opt/supabase-manager/event-worker:ro",
		"--event-worker",
		"/opt/supabase-manager/event-worker",
		"http://127.0.0.1:8081/health/live",
	}
	for _, fragment := range wantFragments {
		if !strings.Contains(out.Compose, fragment) {
			t.Errorf("rendered Compose missing %q", fragment)
		}
	}
	functions := document.Services["functions"]
	if strings.Contains(out.Compose, "FUNCTION_LOG_COLLECTOR") || strings.Contains(out.FunctionsEnv, "FUNCTION_LOG_") {
		t.Fatal("collector-only configuration leaked into user Functions environment")
	}
	dependencies := functions["depends_on"].(map[string]any)
	collectorDependency := dependencies["function-log-collector"].(map[string]any)
	if collectorDependency["condition"] != "service_started" {
		t.Fatalf("collector dependency = %#v", collectorDependency)
	}
	if !containsString(out.EnabledComposeServices, "function-log-collector") {
		t.Fatal("collector missing from enabled lifecycle services")
	}
}

func TestRenderWithoutFunctionsOmitsEventCollector(t *testing.T) {
	cfg := testConfiguration()
	out, err := Project(Input{ProjectID: "project-123", Slug: "no-functions", APIPort: 18001, Configuration: cfg, ProvisionerImageRef: "registry.example/provisioner:release-42"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Compose, "function-log-collector") || strings.Contains(out.Compose, "--event-worker") {
		t.Fatal("functions-disabled output contains event collection wiring")
	}
}

func TestCollectorImageReuseIsIndependentOfOtherServices(t *testing.T) {
	for _, gateway := range []contracts.Gateway{contracts.GatewayEnvoy, contracts.GatewayKong} {
		for _, image := range []string{"supabase-provisioner:local", "registry.example:5000/control/provisioner:2026.12", "registry.example/control/provisioner@sha256:" + strings.Repeat("a", 64)} {
			for _, functions := range []bool{false, true} {
				cfg := testConfiguration()
				cfg.Network.Gateway = gateway
				cfg.Services.Functions = functions
				out, err := Project(Input{ProjectID: "project-123", Slug: "bee", APIPort: 18001, Configuration: cfg, ProvisionerImageRef: image})
				if err != nil {
					t.Fatal(err)
				}
				var document struct {
					Services map[string]struct {
						Image      string `yaml:"image"`
						PullPolicy string `yaml:"pull_policy"`
					} `yaml:"services"`
				}
				if err := yaml.Unmarshal([]byte(out.Compose), &document); err != nil {
					t.Fatal(err)
				}
				collector, present := document.Services["function-log-collector"]
				if present != functions || present && (collector.Image != image || collector.PullPolicy != "never") {
					t.Fatalf("gateway %s, functions %t, image %s: collector = %#v, present = %t", gateway, functions, image, collector, present)
				}
				for name, service := range document.Services {
					if name != "function-log-collector" && (service.Image == image || service.PullPolicy == "never") {
						t.Fatalf("runtime service %s inherited collector image settings: %#v", name, service)
					}
				}
			}
		}
	}
}

func TestRenderFunctionsRequiresConcreteProvisionerImage(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Functions = true
	template := append([]byte(nil), testTemplateCompose...)
	testTemplateCompose = nil
	defer func() { testTemplateCompose = template }()
	if _, err := Project(Input{ProjectID: "project-123", Slug: "functions", APIPort: 18001, Configuration: cfg, TemplateCompose: template}); err == nil || !strings.Contains(err.Error(), "provisioner image") {
		t.Fatalf("Project(missing image) error = %v", err)
	}
	for _, image := range []string{"supabase-provisioner:${MANAGER_IMAGE_TAG}"} {
		if _, err := Project(Input{ProjectID: "project-123", Slug: "functions", APIPort: 18001, Configuration: cfg, ProvisionerImageRef: image}); err == nil || !strings.Contains(err.Error(), "provisioner image") {
			t.Fatalf("Project(image=%q) error = %v", image, err)
		}
	}
}

func toYAML(t *testing.T, value any) string {
	t.Helper()
	encoded, err := yaml.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestRenderRequiresMarkedRuntimeSecrets(t *testing.T) {
	cfg := testConfiguration()
	cfg.Auth.SMTP = contracts.SMTPConfig{Enabled: true, Host: "smtp.example.com", PasswordSet: true}
	if _, err := Project(Input{Slug: "missing", APIPort: 18001, Configuration: cfg}); err == nil || !strings.Contains(err.Error(), "smtp.password") {
		t.Fatal("missing SMTP secret was accepted")
	}
	cfg.Auth.SMTP.PasswordSet = false
	cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"google": {Enabled: true, SecretSet: true}}
	if _, err := Project(Input{Slug: "missing", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{"smtp.password": "ok"}}); err == nil || !strings.Contains(err.Error(), "oauth.google.secret") {
		t.Fatal("missing OAuth secret was accepted")
	}
}

func TestRenderPhoneProviderRegistry(t *testing.T) {
	cases := []struct {
		provider string
		fields   map[string]string
		want     string
	}{
		{"twilio", map[string]string{"accountSid": "AC123", "messageServiceSid": "MG123"}, "GOTRUE_SMS_TWILIO_AUTH_TOKEN"},
		{"messagebird", map[string]string{"originator": "Bee"}, "GOTRUE_SMS_MESSAGEBIRD_ACCESS_KEY"},
		{"textlocal", map[string]string{"sender": "Bee"}, "GOTRUE_SMS_TEXTLOCAL_API_KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			cfg := testConfiguration()
			cfg.Auth.Phone = contracts.PhoneAuthConfig{Enabled: true, Provider: tc.provider, SecretSet: true, Fields: tc.fields}
			out, err := Project(Input{Slug: "phone-" + tc.provider, APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{SecretPhone: "phone-secret"}})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.Compose, tc.want+": ${PHONE_SECRET}") {
				t.Fatalf("missing exact provider secret mapping %s", tc.want)
			}
		})
	}
}

func TestRenderPhoneProviderEnvironmentKeysPreserveSMSPrefix(t *testing.T) {
	cases := []struct {
		provider string
		fields   map[string]string
		env      []string
		compose  []string
		secret   string
	}{
		{
			provider: "twilio",
			fields: map[string]string{
				"accountSid":        "AC123",
				"messageServiceSid": "MG123",
				"verifySid":         "VS123",
			},
			env: []string{
				"SMS_TWILIO_ACCOUNT_SID=AC123",
				"SMS_TWILIO_MESSAGE_SERVICE_SID=MG123",
				"SMS_TWILIO_VERIFY_MESSAGE_SERVICE_SID=VS123",
			},
			compose: []string{
				"GOTRUE_SMS_TWILIO_ACCOUNT_SID: ${SMS_TWILIO_ACCOUNT_SID}",
				"GOTRUE_SMS_TWILIO_MESSAGE_SERVICE_SID: ${SMS_TWILIO_MESSAGE_SERVICE_SID}",
				"GOTRUE_SMS_TWILIO_VERIFY_MESSAGE_SERVICE_SID: ${SMS_TWILIO_VERIFY_MESSAGE_SERVICE_SID}",
				"GOTRUE_SMS_TWILIO_AUTH_TOKEN: ${PHONE_SECRET}",
				"GOTRUE_SMS_TWILIO_VERIFY_AUTH_TOKEN: ${PHONE_SECRET}",
			},
			secret: "PHONE_SECRET=phone-secret",
		},
		{
			provider: "messagebird",
			fields:   map[string]string{"originator": "Bee"},
			env:      []string{"SMS_MESSAGEBIRD_ORIGINATOR=Bee"},
			compose: []string{
				"GOTRUE_SMS_MESSAGEBIRD_ORIGINATOR: ${SMS_MESSAGEBIRD_ORIGINATOR}",
				"GOTRUE_SMS_MESSAGEBIRD_ACCESS_KEY: ${PHONE_SECRET}",
			},
			secret: "PHONE_SECRET=phone-secret",
		},
		{
			provider: "textlocal",
			fields:   map[string]string{"sender": "Bee"},
			env:      []string{"SMS_TEXTLOCAL_SENDER=Bee"},
			compose: []string{
				"GOTRUE_SMS_TEXTLOCAL_SENDER: ${SMS_TEXTLOCAL_SENDER}",
				"GOTRUE_SMS_TEXTLOCAL_API_KEY: ${PHONE_SECRET}",
			},
			secret: "PHONE_SECRET=phone-secret",
		},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			cfg := testConfiguration()
			cfg.Auth.Phone = contracts.PhoneAuthConfig{Enabled: true, Provider: tc.provider, SecretSet: true, Fields: tc.fields}
			out, err := Project(Input{Slug: "phone-" + tc.provider, APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{SecretPhone: "phone-secret"}})
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range tc.env {
				if !strings.Contains(out.Env, line) {
					t.Errorf(".env missing %q", line)
				}
			}
			if !strings.Contains(out.Env, tc.secret) {
				t.Errorf(".env missing secret source %q", tc.secret)
			}
			for _, line := range tc.compose {
				if !strings.Contains(out.Compose, line) {
					t.Errorf("Compose missing %q", line)
				}
			}
			if strings.Contains(out.Compose, "GOTRUE_"+strings.ToUpper(tc.provider)+"_") {
				t.Errorf("Compose dropped SMS prefix for %s", tc.provider)
			}
		})
	}
}

func TestRenderAuthSignupAndEmailChangeTruthTables(t *testing.T) {
	t.Run("signup", func(t *testing.T) {
		cases := []struct {
			name      string
			disable   bool
			allow     bool
			phone     bool
			anonymous bool
			oauth     bool
			wantError bool
		}{
			{name: "enabled", disable: false, allow: true},
			{name: "globally disabled", disable: true, allow: false},
			{name: "mismatched disabled false", disable: false, allow: false, wantError: true},
			{name: "mismatched allowed true", disable: true, allow: true, wantError: true},
			{name: "phone path conflicts", disable: true, allow: false, phone: true, wantError: true},
			{name: "anonymous path conflicts", disable: true, allow: false, anonymous: true, wantError: true},
			{name: "oauth path conflicts", disable: true, allow: false, oauth: true, wantError: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := testConfiguration()
				cfg.Auth.DisableSignup = tc.disable
				cfg.Auth.Email.AllowSignup = tc.allow
				cfg.Auth.Phone.Enabled = tc.phone
				cfg.Auth.AnonymousSignIn = tc.anonymous
				if tc.oauth {
					cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"google": {Enabled: true}}
				}
				out, err := Project(Input{Slug: "auth-signup-" + strings.ReplaceAll(tc.name, " ", "-"), APIPort: 18001, Configuration: cfg})
				if tc.wantError {
					if err == nil || !strings.Contains(err.Error(), "auth") {
						t.Fatalf("Project() error = %v, want auth field error", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				want := "DISABLE_SIGNUP=" + boolString(tc.disable)
				if !strings.Contains(out.Env, want) {
					t.Fatalf(".env missing exact global mapping %q", want)
				}
				if !strings.Contains(out.Compose, "GOTRUE_DISABLE_SIGNUP: ${DISABLE_SIGNUP}") {
					t.Fatal("Compose missing exact GOTRUE_DISABLE_SIGNUP mapping")
				}
			})
		}
	})

	t.Run("secure email change", func(t *testing.T) {
		cases := []struct {
			name         string
			secure       bool
			double       bool
			wantError    bool
			wantEnvValue string
		}{
			{name: "both disabled", secure: false, double: false, wantEnvValue: "false"},
			{name: "both enabled", secure: true, double: true, wantEnvValue: "true"},
			{name: "secure only", secure: true, double: false, wantError: true},
			{name: "double only", secure: false, double: true, wantError: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := testConfiguration()
				cfg.Auth.Email.SecureEmailChange = tc.secure
				cfg.Auth.Email.DoubleConfirmChanges = tc.double
				out, err := Project(Input{Slug: "auth-email-" + strings.ReplaceAll(tc.name, " ", "-"), APIPort: 18001, Configuration: cfg})
				if tc.wantError {
					if err == nil || !strings.Contains(err.Error(), "secureEmailChange") {
						t.Fatalf("Project() error = %v, want secureEmailChange field error", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(out.Env, "SECURE_EMAIL_CHANGE_ENABLED="+tc.wantEnvValue) {
					t.Fatalf(".env missing pinned capability value %q", tc.wantEnvValue)
				}
				if !strings.Contains(out.Compose, "GOTRUE_MAILER_SECURE_EMAIL_CHANGE_ENABLED: ${SECURE_EMAIL_CHANGE_ENABLED}") {
					t.Fatal("Compose missing official secure email change mapping")
				}
			})
		}
	})

	t.Run("official email security settings", func(t *testing.T) {
		cfg := testConfiguration()
		cfg.Auth.ManualLinking = true
		cfg.Auth.Email.SecurePasswordChange = true
		cfg.Auth.Email.RequireCurrentPassword = true
		cfg.Auth.Email.PreventLeakedPasswords = true
		cfg.Auth.Email.MinimumPasswordLength = 12
		cfg.Auth.Email.PasswordRequirements = "lowercase:uppercase:number"
		cfg.Auth.Email.EmailOTPExpiration = 7200
		cfg.Auth.Email.EmailOTPLength = 10
		out, err := Project(Input{Slug: "auth-email-official", APIPort: 18001, Configuration: cfg})
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"MANUAL_LINKING_ENABLED=true",
			"SECURE_PASSWORD_CHANGE_ENABLED=true",
			"REQUIRE_CURRENT_PASSWORD=true",
			"PREVENT_LEAKED_PASSWORDS=true",
			"PASSWORD_MIN_LENGTH=12",
			"PASSWORD_REQUIRED_CHARACTERS=lowercase:uppercase:number",
			"MAILER_OTP_EXP=7200",
			"MAILER_OTP_LENGTH=10",
		} {
			if !strings.Contains(out.Env, want) {
				t.Errorf(".env missing %q", want)
			}
		}
		for _, want := range []string{
			"GOTRUE_SECURITY_MANUAL_LINKING_ENABLED: ${MANUAL_LINKING_ENABLED}",
			"GOTRUE_SECURITY_UPDATE_PASSWORD_REQUIRE_REAUTHENTICATION: ${SECURE_PASSWORD_CHANGE_ENABLED}",
			"GOTRUE_SECURITY_UPDATE_PASSWORD_REQUIRE_CURRENT_PASSWORD: ${REQUIRE_CURRENT_PASSWORD}",
			"GOTRUE_PASSWORD_HIBP_ENABLED: ${PREVENT_LEAKED_PASSWORDS}",
			"GOTRUE_PASSWORD_MIN_LENGTH: ${PASSWORD_MIN_LENGTH}",
			"GOTRUE_PASSWORD_REQUIRED_CHARACTERS: ${PASSWORD_REQUIRED_CHARACTERS}",
			"GOTRUE_MAILER_OTP_EXP: ${MAILER_OTP_EXP}",
			"GOTRUE_MAILER_OTP_LENGTH: ${MAILER_OTP_LENGTH}",
		} {
			if !strings.Contains(out.Compose, want) {
				t.Errorf("Compose missing %q", want)
			}
		}
	})
}

func TestRenderRequiresGeneratedRealtimeCredential(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Realtime = true
	secrets := contracts.ProjectSecrets{DatabasePassword: "database", JWTSecret: "jwt", SecretKeyBase: "key"}
	if _, err := Project(Input{Slug: "missing-generated", APIPort: 18001, Configuration: cfg, Secrets: secrets}); err == nil || !strings.Contains(err.Error(), "realtimeDbEncryptionKey") {
		t.Fatal("missing generated realtime credential was accepted")
	}
}

func TestCompactRuntimeOnlyChangesWorkerAndGCDefaults(t *testing.T) {
	for _, gateway := range []contracts.Gateway{contracts.GatewayEnvoy, contracts.GatewayKong} {
		for mask := 0; mask < 16; mask++ {
			cfg := testConfiguration()
			cfg.Network.Gateway = gateway
			cfg.Services.Realtime = mask&1 != 0
			cfg.Services.Storage = mask&2 != 0
			cfg.Services.Supavisor = mask&4 != 0
			cfg.Services.Logs = mask&8 != 0
			cfg.Services.Vector = cfg.Services.Logs
			input := Input{Slug: "profile", APIPort: 18001, Configuration: cfg,
				RuntimeSecrets: map[string]string{SecretLogsPublic: "public", SecretLogsPrivate: "private"}}
			compact, err := Project(input)
			if err != nil {
				t.Fatal(err)
			}
			input.UseUpstreamResources = true
			upstream, err := Project(input)
			if err != nil {
				t.Fatal(err)
			}
			decode := func(data string) map[string]any {
				t.Helper()
				var doc map[string]any
				if err := yaml.Unmarshal([]byte(data), &doc); err != nil {
					t.Fatal(err)
				}
				return doc
			}
			doc := decode(compact.Compose)
			realtime, enabled := doc["services"].(map[string]any)["realtime"].(map[string]any)
			if enabled != cfg.Services.Realtime {
				t.Fatalf("Realtime selection changed for gateway=%s mask=%d", gateway, mask)
			}
			if enabled {
				want := map[string]any{"default": map[string]any{"aliases": []any{"realtime-dev.supabase-realtime"}}}
				if _, globalName := realtime["container_name"]; globalName || !reflect.DeepEqual(realtime["networks"], want) {
					t.Fatalf("gateway=%s mask=%d: Realtime needs a project-local tenant hostname", gateway, mask)
				}
			}
			for name, raw := range doc["services"].(map[string]any) {
				service := raw.(map[string]any)
				env, _ := service["environment"].(map[string]any)
				switch name {
				case "api-gw":
					if gateway == contracts.GatewayEnvoy {
						delete(service, "command")
					}
				case "rest":
					delete(env, "GHCRTS")
				case "studio", "meta", "storage":
					delete(env, "NODE_OPTIONS")
				case "realtime", "supavisor", "analytics":
					delete(env, "ERL_FLAGS")
				}
			}
			if !reflect.DeepEqual(doc, decode(upstream.Compose)) || compact.Env != upstream.Env || compact.FunctionsEnv != upstream.FunctionsEnv {
				t.Fatalf("profile changed other service settings for gateway=%s mask=%d", gateway, mask)
			}
		}
	}
}

func TestCompactRuntimePreservesTemplateOverrides(t *testing.T) {
	for _, tc := range []struct{ service, image, key string }{
		{"studio", "supabase/studio:v1", "NODE_OPTIONS"},
		{"storage", "supabase/storage-api:v1", "NODE_OPTIONS"},
		{"rest", "postgrest/postgrest:v14", "GHCRTS"},
		{"analytics", "supabase/logflare:1", "ERL_FLAGS"},
		{"realtime", "supabase/realtime:2", "ERL_AFLAGS"},
		{"supavisor", "supabase/supavisor:2", "ERL_ZFLAGS"},
	} {
		for _, value := range []any{nil, "", "custom"} {
			env := map[string]any{tc.key: value}
			applyCompactResources(tc.service, tc.image, map[string]any{"environment": env})
			if len(env) != 1 || env[tc.key] != value {
				t.Fatalf("%s changed explicit %s=%v: %v", tc.service, tc.key, value, env)
			}
		}
		env := map[string]any{}
		applyCompactResources(tc.service, "custom/"+tc.image, map[string]any{"environment": env})
		if len(env) > 0 {
			t.Fatalf("unknown %s image received %v", tc.service, env)
		}
	}
	for _, entry := range []any{nil, []any{"/bin/sh", "/custom.sh"}, []any{"/bin/sh", "/docker-entrypoint.sh"}} {
		service := map[string]any{"entrypoint": entry, "command": "custom"}
		applyCompactResources("api-gw", "envoyproxy/envoy:v1", service)
		if service["command"] != "custom" {
			t.Fatal("overwrote gateway command")
		}
	}
}

func TestRenderGoldenFixtures(t *testing.T) {
	cases := []struct {
		name, fixture string
		configure     func(*contracts.ProjectConfiguration)
		secrets       map[string]string
	}{
		{"lightweight", "lightweight.golden.yml", func(*contracts.ProjectConfiguration) {}, nil},
		{"standard", "standard.golden.yml", func(c *contracts.ProjectConfiguration) {
			c.Services.Realtime = true
			c.Services.Storage = true
			c.Services.Imgproxy = true
			c.Services.Functions = true
			c.Services.Supavisor = true
		}, nil},
		{"full", "full.golden.yml", func(c *contracts.ProjectConfiguration) {
			c.Services.Realtime = true
			c.Services.Storage = true
			c.Services.Imgproxy = true
			c.Services.Functions = true
			c.Services.Supavisor = true
			c.Services.Logs = true
			c.Services.Vector = true
		}, map[string]string{"logs.publicAccessToken": "public", "logs.privateAccessToken": "private"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfiguration()
			tc.configure(&cfg)
			out, err := Project(Input{Slug: tc.name, APIPort: 18001, Configuration: cfg, RuntimeSecrets: tc.secrets})
			if err != nil {
				t.Fatal(err)
			}
			golden, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			var expected, actual any
			if err := yaml.Unmarshal(golden, &expected); err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal([]byte(out.Compose), &actual); err != nil {
				t.Fatal(err)
			}
			actualServices := actual.(map[string]any)["services"].(map[string]any)
			if _, ok := actualServices["auth-templates"]; !ok {
				t.Fatal("generated Auth template service is missing")
			}
			delete(actualServices, "auth-templates")
			expectedCanonical, err := yaml.Marshal(expected)
			if err != nil {
				t.Fatal(err)
			}
			actualCanonical, err := yaml.Marshal(actual)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(expectedCanonical, actualCanonical) {
				t.Fatalf("canonical Compose differs from %s", tc.fixture)
			}
		})
	}
	cfg := testConfiguration()
	cfg.Auth.Email.ConfirmEmail = true
	cfg.Auth.RedirectURLs = []string{"https://example.com/callback"}
	cfg.Auth.SMTP = contracts.SMTPConfig{Enabled: true, Host: "smtp.example.com", Port: 587, Username: "mailer", SenderEmail: "noreply@example.com", SenderName: "Example"}
	cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"google": {Enabled: true, ClientID: "google-client", SecretSet: true}}
	out, err := Project(Input{Slug: "custom", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{"smtp.password": "smtp-secret", "oauth.google.secret": "oauth-secret"}, TemplateCompose: []byte(testCompose)})
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile(filepath.Join("testdata", "custom-auth.env.golden"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(golden), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.Contains(out.Env, line) {
			t.Errorf("custom auth golden line missing: %q", line)
		}
	}
}

func TestRenderAllOAuthProvidersAndSpecialFields(t *testing.T) {
	cfg := testConfiguration()
	cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{}
	runtime := map[string]string{}
	for _, name := range contracts.OAuthProviderNames {
		cfg.Auth.OAuth[name] = contracts.OAuthProviderConfig{Enabled: true, ClientID: name + "-client", SecretSet: true}
		runtime["oauth."+name+".secret"] = name + "-secret"
	}
	cfg.Auth.OAuth["google"] = contracts.OAuthProviderConfig{Enabled: true, ClientID: "google-client", SecretSet: true, Fields: map[string]string{"skipNonceChecks": "true", "allowUsersWithoutEmail": "true"}}
	cfg.Auth.OAuth["azure"] = contracts.OAuthProviderConfig{Enabled: true, ClientID: "azure-client", SecretSet: true, Fields: map[string]string{"tenantUrl": "https://login.microsoftonline.com/tenant"}}
	cfg.Auth.OAuth["github"] = contracts.OAuthProviderConfig{Enabled: true, ClientID: "github-client", SecretSet: true, Fields: map[string]string{"enterpriseUrl": "https://github.example.com"}}
	cfg.Auth.OAuth["gitlab"] = contracts.OAuthProviderConfig{Enabled: true, ClientID: "gitlab-client", SecretSet: true, Fields: map[string]string{"selfHostedUrl": "https://gitlab.example.com"}}
	cfg.Auth.OAuth["keycloak"] = contracts.OAuthProviderConfig{Enabled: true, ClientID: "keycloak-client", SecretSet: true, Fields: map[string]string{"realmUrl": "https://keycloak.example.com/realms/example"}}
	out, err := Project(Input{Slug: "oauth", APIPort: 18001, Configuration: cfg, RuntimeSecrets: runtime})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range contracts.OAuthProviderNames {
		provider := providerDefinitionFor(name)
		if !strings.Contains(out.Env, provider.Name+"_ENABLED=true") || !strings.Contains(out.Compose, "GOTRUE_EXTERNAL_"+provider.Name+"_ENABLED") {
			t.Errorf("provider %s missing", name)
		}
	}
	for _, key := range []string{"GOTRUE_EXTERNAL_AZURE_URL", "GOTRUE_EXTERNAL_GITHUB_URL", "GOTRUE_EXTERNAL_GITLAB_URL", "GOTRUE_EXTERNAL_KEYCLOAK_URL"} {
		if !strings.Contains(out.Compose, key) {
			t.Errorf("special provider key missing: %s", key)
		}
	}
	for _, key := range []string{"GOTRUE_EXTERNAL_GOOGLE_SKIP_NONCE_CHECK", "GOTRUE_EXTERNAL_GOOGLE_EMAIL_OPTIONAL"} {
		if !strings.Contains(out.Compose, key) {
			t.Errorf("common provider key missing: %s", key)
		}
	}
	if strings.Contains(out.Compose, "GOTRUE_EXTERNAL_GOOGLE_SKIPNONCECHECKS") || strings.Contains(out.Compose, "GOTRUE_EXTERNAL_GOOGLE_ALLOWUSERSWITHOUTEMAIL") {
		t.Error("common provider fields were emitted with invalid environment names")
	}
}

func TestRenderOAuthOptionalFieldsHaveExplicitDefaults(t *testing.T) {
	cfg := testConfiguration()
	cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{
		"google": {Enabled: true, ClientID: "google-client", SecretSet: true},
		"github": {Enabled: true, ClientID: "github-client", SecretSet: true},
		"gitlab": {Enabled: true, ClientID: "gitlab-client", SecretSet: true, Fields: map[string]string{"selfHostedUrl": ""}},
	}
	out, err := Project(Input{
		Slug:           "oauth-optional-booleans",
		APIPort:        18001,
		Configuration:  cfg,
		RuntimeSecrets: map[string]string{"oauth.google.secret": "oauth-secret", "oauth.github.secret": "gh-secret", "oauth.gitlab.secret": "gl-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"GOOGLE_SKIP_NONCE_CHECK=false", "GOOGLE_EMAIL_OPTIONAL=false", `GITHUB_URL=""`, `GITLAB_URL=""`} {
		if !strings.Contains(out.Env, line) {
			t.Fatalf(".env missing explicit OAuth default %q:\n%s", line, out.Env)
		}
	}
}

func TestRenderStorageModesAndR2Endpoint(t *testing.T) {
	for _, backend := range []contracts.StorageBackend{contracts.StorageBackendLocal, contracts.StorageBackendS3, contracts.StorageBackendAWSS3, contracts.StorageBackendR2} {
		t.Run(string(backend), func(t *testing.T) {
			cfg := testConfiguration()
			cfg.Storage.Backend = backend
			cfg.Storage.Bucket = "bucket"
			cfg.Storage.Region = "us-east-1"
			cfg.Storage.AccessKeyID = "access"
			cfg.Storage.Endpoint = "https://s3.example.com"
			cfg.Storage.SecretAccessKeySet = backend != contracts.StorageBackendLocal
			if backend == contracts.StorageBackendR2 {
				cfg.Storage.Endpoint = ""
				cfg.Storage.AccountID = "account"
			}
			secrets := map[string]string{}
			if cfg.Storage.SecretAccessKeySet {
				secrets[SecretStorageKey] = "secret"
			}
			out, err := Project(Input{Slug: "storage", APIPort: 18001, Configuration: cfg, RuntimeSecrets: secrets, PreviousFilePrefix: new(string)})
			if err != nil {
				t.Fatal(err)
			}
			want := "STORAGE_BACKEND=file"
			if backend != contracts.StorageBackendLocal {
				want = "STORAGE_BACKEND=s3"
			}
			if !strings.Contains(out.Env, want) {
				t.Errorf("missing backend mapping %q", want)
			}
			if !strings.Contains(out.Env, "GLOBAL_S3_BUCKET=bucket\n") {
				t.Error("explicit storage bucket changed")
			}
			if backend == contracts.StorageBackendR2 && !strings.Contains(out.Env, "GLOBAL_S3_ENDPOINT=https://account.r2.cloudflarestorage.com") {
				t.Error("missing R2 endpoint")
			}
		})
	}
}

func TestRenderS3ProtocolCanBeEnabledIndependently(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Storage = true
	cfg.Storage.S3CompatibleAPI = true
	cfg.Storage.Backend = contracts.StorageBackendLocal
	out, err := Project(Input{Slug: "s3-protocol", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{SecretS3Access: "access", SecretS3Secret: "secret"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "S3_PROTOCOL_ACCESS_KEY_ID=access") || !strings.Contains(out.Compose, "S3_PROTOCOL_ACCESS_KEY_ID") {
		t.Fatal("S3 protocol configuration missing")
	}
}

func TestRenderRejectsCaddyBeforeComposeGeneration(t *testing.T) {
	cfg := testConfiguration()
	cfg.Database.Version = "15"
	cfg.Network.Gateway = contracts.GatewayKong
	if _, err := Project(Input{Slug: "legacy-pg15", APIPort: 18002, Configuration: cfg}); err == nil || !strings.Contains(err.Error(), "database.version") {
		t.Fatalf("Project() error = %v, want legacy database.version rejection", err)
	}
	cfg.Database.Version = "17"
	cfg.Network.Gateway = contracts.GatewayEnvoy
	cfg.Network.HTTPSMode = contracts.HTTPSModeCaddy
	if out, err := Project(Input{Slug: "pg17-caddy", APIPort: 18003, Configuration: cfg}); err == nil || !strings.Contains(err.Error(), "network.httpsMode") || !strings.Contains(err.Error(), "external reverse proxy") || out.Compose != "" {
		t.Fatalf("legacy Caddy render = output %q, error %v; want migration guard before Compose", out.Compose, err)
	}
	cfg.Network.HTTPSMode = contracts.HTTPSModeExternal
	out, err := Project(Input{Slug: "pg17-external", APIPort: 18003, Configuration: cfg})
	if err != nil {
		t.Fatalf("external reverse proxy render rejected: %v", err)
	}
	if strings.Contains(out.Compose, "  caddy:") {
		t.Fatal("external HTTPS Compose unexpectedly contains Caddy service")
	}
}

func TestRenderR2ForcesCompatibleStorageOptions(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Storage = true
	cfg.Storage = contracts.StorageConfig{
		Backend: contracts.StorageBackendR2, AccountID: "account", Bucket: "bucket",
		ForcePathStyle: false, UploadFileSizeLimit: 123456,
	}
	out, err := Project(Input{Slug: "r2", APIPort: 18001, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "GLOBAL_S3_FORCE_PATH_STYLE=true\n") {
		t.Fatal("R2 path-style compatibility option missing from dotenv")
	}
	if !strings.Contains(out.Compose, "GLOBAL_S3_FORCE_PATH_STYLE: ${GLOBAL_S3_FORCE_PATH_STYLE}") || !strings.Contains(out.Compose, "TUS_ALLOW_S3_TAGS: \"false\"") {
		t.Fatal("R2 storage compatibility options missing from Compose")
	}
}

func TestRenderR2DerivedEndpointUsesHTTPSProtocol(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Storage = true
	cfg.Storage = contracts.StorageConfig{
		Backend: contracts.StorageBackendR2, AccountID: "0123456789abcdef0123456789abcdef", Bucket: "bucket",
	}
	out, err := Project(Input{Slug: "r2-protocol", APIPort: 18001, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "GLOBAL_S3_PROTOCOL=https\n") {
		t.Fatalf("R2 dotenv missing HTTPS protocol:\n%s", out.Env)
	}
	if !strings.Contains(out.Compose, "GLOBAL_S3_PROTOCOL: ${GLOBAL_S3_PROTOCOL}") {
		t.Fatalf("storage service environment is missing GLOBAL_S3_PROTOCOL:\n%s", out.Compose)
	}
}

func TestRenderStorageFileSizeLimit(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Storage = true
	cfg.Storage.UploadFileSizeLimit = 987654321
	out, err := Project(Input{Slug: "storage-limit", APIPort: 18001, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "STORAGE_FILE_SIZE_LIMIT=987654321\n") {
		t.Fatal("typed storage file-size limit missing from dotenv")
	}
	if !strings.Contains(out.Compose, "FILE_SIZE_LIMIT: ${STORAGE_FILE_SIZE_LIMIT}") {
		t.Fatal("storage FILE_SIZE_LIMIT is not wired to dotenv")
	}
}

func TestRenderRealtimeDatabaseAndPoolerTuning(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Realtime = true
	cfg.Services.Supavisor = true
	cfg.Database.MaxConnections = 321
	cfg.Database.SharedBuffers = "256MB"
	cfg.Realtime.MaxConnections = 88
	cfg.Realtime.DatabasePoolSize = 12
	cfg.Realtime.LogLevel = contracts.LogLevelDebug
	cfg.Pooler.SessionPort = 6544
	cfg.Pooler.TransactionPort = 6543
	cfg.Pooler.PoolSize = 20
	cfg.Pooler.MaxClientConnections = 100
	out, err := Project(Input{Slug: "tuning", APIPort: 18001, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"max_connections=321", "shared_buffers=256MB", "REALTIME_MAX_CONNECTIONS", "REALTIME_DB_POOL_SIZE", "REALTIME_LOG_LEVEL", "127.0.0.1:6544:5432", "127.0.0.1:6543:6543"} {
		if !strings.Contains(out.Compose, want) && !strings.Contains(out.Env, want) {
			t.Errorf("tuning mapping missing %s", want)
		}
	}
}

func TestRenderKeepsSupavisorInternalPoolIndependent(t *testing.T) {
	cfg := testConfiguration()
	cfg.Services.Supavisor = true
	out, err := Project(Input{Slug: "pool-default", APIPort: 18001, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "POOLER_DEFAULT_POOL_SIZE=20\n") || !strings.Contains(out.Env, "POOLER_DB_POOL_SIZE=5\n") {
		t.Fatalf("default pool mapping missing: %s", out.Env)
	}
	cfg.Pooler.InternalDBPoolSize = 9
	out, err = Project(Input{Slug: "pool-custom", APIPort: 18001, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Env, "POOLER_DEFAULT_POOL_SIZE=20\n") || !strings.Contains(out.Env, "POOLER_DB_POOL_SIZE=9\n") {
		t.Fatalf("independent pool mapping missing: %s", out.Env)
	}
}

func TestValidSharedBuffers(t *testing.T) {
	for _, value := range []string{"1B", "1kB", "256MB", "1GB", "1TB", "1KiB", "1MiB", "1GiB", "1TiB"} {
		if !validSharedBuffers(value) {
			t.Errorf("validSharedBuffers(%q) = false", value)
		}
	}
	for _, value := range []string{"0MB", "128", "-1MB", "10XB", "256MB; touch /tmp/pwned", "$(id)", " 256MB", "256MB "} {
		if validSharedBuffers(value) {
			t.Errorf("validSharedBuffers(%q) = true", value)
		}
	}
}

func TestRenderServiceSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*contracts.ProjectConfiguration)
		want      []string
		no        []string
	}{
		{name: "standard", configure: func(c *contracts.ProjectConfiguration) {}, want: []string{"db", "envoy", "auth", "rest", "meta", "studio"}, no: []string{"realtime", "storage", "functions", "supavisor"}},
		{name: "full", configure: func(c *contracts.ProjectConfiguration) {
			c.Services.Realtime = true
			c.Services.Storage = true
			c.Services.Imgproxy = true
			c.Services.Functions = true
			c.Services.Supavisor = true
			c.Services.Logs = true
			c.Services.Vector = true
		}, want: []string{"realtime", "storage", "imgproxy", "functions", "supavisor"}, no: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfiguration()
			tc.configure(&cfg)
			var compose []byte
			if tc.name != "full" {
				compose = []byte(testCompose)
			}
			secrets := map[string]string{"logs.publicAccessToken": "public", "logs.privateAccessToken": "private"}
			out, err := Project(Input{Slug: "bee", APIPort: 18001, Configuration: cfg, RuntimeSecrets: secrets, TemplateCompose: compose})
			if err != nil {
				t.Fatal(err)
			}
			for _, service := range tc.want {
				if !strings.Contains(out.Compose, "  "+service+":") {
					t.Errorf("missing service %s", service)
				}
			}
			for _, service := range tc.no {
				if strings.Contains(out.Compose, "  "+service+":") {
					t.Errorf("unexpected service %s", service)
				}
			}
		})
	}
}

func TestRenderR2RegionIgnoresLocationHints(t *testing.T) {
	for _, region := range []string{"", "auto", "Asia-Pacific (APAC)", "apac", "us-east-1"} {
		t.Run(region, func(t *testing.T) {
			cfg := testConfiguration()
			cfg.Services.Storage = true
			cfg.Storage = contracts.StorageConfig{Backend: contracts.StorageBackendR2, AccountID: "account", Bucket: "bucket", Region: region}
			out, err := Project(Input{Slug: "r2-region", APIPort: 18001, Configuration: cfg})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.Env, "\nREGION=auto\n") {
				t.Errorf("R2 region %q must render as auto", region)
			}
		})
	}
	for _, backend := range []contracts.StorageBackend{contracts.StorageBackendS3, contracts.StorageBackendAWSS3} {
		if got := storageRegion(contracts.StorageConfig{Backend: backend, Region: "ap-southeast-1"}); got != "ap-southeast-1" {
			t.Errorf("%s region changed to %q", backend, got)
		}
	}
}

func TestFunctionsUseExactlyOneManagedEventWorker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command any
	}{
		{"older template", []string{"start", "--user-worker-request-idle-timeout", "150000", "--main-service", "/home/deno/functions/main"}},
		{"v0.8.6", []any{"start", "--user-worker-request-idle-timeout", "150000", "--event-worker", "/home/deno/functions/main/events", "--main-service", "/home/deno/functions/main"}},
		{"inline option and duplicate", []any{"start", "--event-worker=/existing", "--user-worker-request-idle-timeout", "150000", "--main-service", "/home/deno/functions/main", "--event-worker", "/other"}},
		{"missing value before next flag", []any{"start", "--user-worker-request-idle-timeout", "150000", "--event-worker", "--main-service", "/home/deno/functions/main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			functions := map[string]any{"command": tc.command}
			injectFunctionLogCollection(map[string]any{"functions": functions}, Input{})
			want := []any{"start", "--user-worker-request-idle-timeout", "150000", "--main-service", "/home/deno/functions/main", "--event-worker", "/opt/supabase-manager/event-worker"}
			if got := functions["command"]; !reflect.DeepEqual(got, want) {
				t.Fatalf("wrong Functions command: %v", got)
			}
			if again := managedEventWorkerCommand(want); !reflect.DeepEqual(again, want) {
				t.Fatalf("repeated injection changed arguments: %v", again)
			}
		})
	}
}

func TestXAndTwitterUseIndependentCredentials(t *testing.T) {
	for _, names := range [][]string{{"x"}, {"twitter"}, {"x", "twitter"}} {
		t.Run(strings.Join(names, "-"), func(t *testing.T) {
			cfg := testConfiguration()
			cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{}
			secrets := map[string]string{}
			for _, name := range names {
				cfg.Auth.OAuth[name] = contracts.OAuthProviderConfig{Enabled: true, ClientID: name + "-client", SecretSet: true}
				secrets["oauth."+name+".secret"] = name + "-secret"
			}
			out, err := Project(Input{Slug: "oauth", APIPort: 18001, Configuration: cfg, RuntimeSecrets: secrets})
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"x", "twitter"} {
				prefix := strings.ToUpper(name) + "_"
				_, want := cfg.Auth.OAuth[name]
				for _, field := range []string{"ENABLED", "CLIENT_ID", "SECRET", "REDIRECT_URI", "SKIP_NONCE_CHECK", "EMAIL_OPTIONAL"} {
					key := "GOTRUE_EXTERNAL_" + prefix + field
					if strings.Contains(out.Compose, key) != want {
						t.Errorf("unexpected mapping for %s", key)
					}
					if want && field != "REDIRECT_URI" && !strings.Contains(out.Compose, key+": ${"+prefix+field+"}") {
						t.Errorf("wrong source for %s", key)
					}
				}
				for _, suffix := range []string{"CLIENT_ID=" + name + "-client", "SECRET=" + name + "-secret", "ENABLED=true"} {
					if strings.Contains(out.Env, "\n"+prefix+suffix+"\n") != want {
						t.Errorf("unexpected %s credential mapping", name)
					}
				}
			}
		})
	}
}

func TestCaptchaEnvironment(t *testing.T) {
	for _, provider := range []string{"turnstile", "hcaptcha"} {
		cfg := testConfiguration()
		cfg.Auth.Captcha = &contracts.CaptchaConfig{Enabled: true, Provider: provider, SiteKey: "public-test", SecretSet: true}
		in := Input{Slug: "captcha", APIPort: 18001, Configuration: cfg}
		if _, err := Project(in); err == nil {
			t.Fatal("accepted missing CAPTCHA credential")
		}
		in.RuntimeSecrets = map[string]string{"captcha.secret": "private-test"}
		out, err := Project(in)
		if err != nil {
			t.Fatal(err)
		}
		for key, want := range map[string]string{"ENABLED": "true", "PROVIDER": provider, "SECRET": "private-test"} {
			if !strings.Contains(out.Compose, "GOTRUE_SECURITY_CAPTCHA_"+key+": ${CAPTCHA_"+key+"}") || !strings.Contains(out.Env, "\nCAPTCHA_"+key+"="+want+"\n") {
				t.Fatal("wrong CAPTCHA mapping", key)
			}
		}
		if strings.Contains(out.Compose, "private-test") || strings.Contains(out.Env, "public-test") {
			t.Fatal("wrong key exposure")
		}
		cfg.Auth.Captcha.Enabled = false
		out, err = Project(in)
		if err != nil || strings.Contains(out.Compose, "GOTRUE_SECURITY_CAPTCHA") || strings.Contains(out.Env, "private-test") {
			t.Fatal("disabled CAPTCHA leaked", err)
		}
	}
}
