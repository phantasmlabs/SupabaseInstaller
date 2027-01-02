package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/configuration"
	"supabase-manager/apps/manager/internal/operation"
	projectservice "supabase-manager/apps/manager/internal/project"
	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func configurationReadFixture(t testing.TB) (http.Handler, contracts.ProjectConfiguration) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	plain := contracts.ServiceCapacity{Replicas: 1}
	pooled := contracts.ServiceCapacity{Replicas: 2, Pool: 2, Surge: 1}
	cfg.Database.Capacity = &contracts.ProjectCapacity{Gateway: plain, Supavisor: plain, REST: pooled, Auth: pooled, Storage: pooled, Functions: pooled, Operations: 11, Reconnect: 7}
	cfg.Database.MaxConnections = 500
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	h := configurationHandlers{options: ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(database, nil)}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{id}/configuration", h.get)
	return mux, cfg
}

// Measures the redacted SQLite read and serialization without WAN or login.
func BenchmarkConfigurationRead(b *testing.B) {
	mux, _ := configurationReadFixture(b)
	req := httptest.NewRequest(http.MethodGet, "/api/projects/bee/configuration", nil)
	b.ReportAllocs()
	for b.Loop() {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != 200 {
			b.Fatal(response.Code)
		}
	}
}

func TestConfigurationHTTPGetRedactsSecretLeaves(t *testing.T) {
	mux, cfg := configurationReadFixture(t)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/bee/configuration", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body = %s", response.Code, response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Budget contracts.HAConnections `json:"connectionBudget"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Budget != cfg.ConnectionBudget() {
		t.Fatalf("stored budget mismatch: %+v %v", result.Budget, err)
	}
	if _, ok := payload["anonKey"]; ok || strings.Contains(response.Body.String(), "service_role") || strings.Contains(response.Body.String(), "jwt_secret") {
		t.Fatalf("configuration response leaked secret material: %s", response.Body.String())
	}
}

func TestConfigurationHTTPOAuthPatchUsesProviderSubresource(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	operations := operation.NewService(database, func() string { return "oauth-op" }, time.Now)
	manager := configuration.NewOrchestrator(database, operations)
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: manager})
	body := strings.NewReader(`{"value":{"enabled":false,"clientId":"","secretSet":false,"secret":{"action":""},"fields":{}}}`)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/bee/configuration/oauth/google", body))
	if response.Code != http.StatusAccepted {
		t.Fatalf("OAuth PATCH status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestOfficialRuntimeSyncQueuesAConfigurationReconcile(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(database, operation.NewService(database, func() string { return "sync-op" }, time.Now))})

	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/bee/runtime/sync", nil))
	if response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), `"operationId":"sync-op"`) {
		t.Fatalf("status/body = %d/%s", response.Code, response.Body.String())
	}
}

func TestOfficialRuntimeSyncAcceptsLegacyStoredJWTExpiry(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.Auth.JWTExpiry = 0 // Legacy saved configurations omitted this default.
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(database, operation.NewService(database, func() string { return "legacy-sync-op" }, time.Now))})

	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/bee/runtime/sync", nil))
	if response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), `"operationId":"legacy-sync-op"`) {
		t.Fatalf("status/body = %d/%s", response.Code, response.Body.String())
	}
}

func TestFunctionsPatchAcceptsLegacyStoredCompatibilityDefaults(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetStandard)
	cfg.Auth.JWTExpiry = 0              // Existing projects created before the compatibility default.
	cfg.Storage.UploadFileSizeLimit = 0 // Existing projects created before upload limits were persisted.
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	cipher, err := managersecrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(database, operation.NewService(database, func() string { return "functions-op" }, time.Now), cipher)})
	body := strings.NewReader(`{"value":{"defaultJwtVerification":true,"variables":[{"name":"ANY_SECRET","valueSet":true,"value":{"action":"replace","value":"secret-value"}}]}}`)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/bee/configuration/functions", body))
	if response.Code != http.StatusAccepted {
		t.Fatalf("Functions PATCH status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestConfigurationHTTPRejectsUnsupportedNetworkFields(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(database, nil)})
	body := strings.NewReader(`{"value":{"gateway":"envoy","httpsMode":"external","certificate":"unexpected"}}`)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/bee/configuration/network", body))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported network field status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestConfigurationHTTPTLSUploadStagesCertificateAndQueuesNetworkUpdate(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "edge.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "edge", Name: "Edge", Slug: "edge", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	stager := &fakeManagedTLSStager{}
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{
		Orchestrator: configuration.NewOrchestrator(database, operation.NewService(database, func() string { return "tls-op" }, time.Now)),
		ManagedTLS:   stager,
	})
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("certificateName", "platform-origin"); err != nil {
		t.Fatal(err)
	}
	certificate, err := form.CreateFormFile("certificate", "certificate.pem")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := certificate.Write([]byte("certificate-pem")); err != nil {
		t.Fatal(err)
	}
	privateKey, err := form.CreateFormFile("privateKey", "private-key.pem")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := privateKey.Write([]byte("private-key-pem")); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPatch, "/api/projects/edge/configuration/network/tls", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("TLS upload status = %d, body = %s", response.Code, response.Body.String())
	}
	if stager.input.CertificateName != "platform-origin" || stager.input.BaseDomain != "example.com" {
		t.Fatalf("stager input = %#v", stager.input)
	}
	if string(stager.input.CertificatePEM) != "certificate-pem" || string(stager.input.PrivateKeyPEM) != "private-key-pem" {
		t.Fatalf("TLS material did not reach stager")
	}
	snapshot, err := database.GetConfiguration(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Configuration.Network.ManagedTLS; got == nil || got.CertificateName != "platform-origin" || got.CertificateFile != "/etc/nginx/ssl/platform-origin-example.pem" {
		t.Fatalf("managed TLS was not persisted safely: %#v", got)
	}
}

func TestConfigurationHTTPPersistsTLSCertificateNameWithoutUpload(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "edge.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "edge", Name: "Edge", Slug: "edge", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{
		Orchestrator: configuration.NewOrchestrator(database, operation.NewService(database, func() string { return "tls-name-op" }, time.Now)),
	})
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("certificateName", "platform-origin"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPatch, "/api/projects/edge/configuration/network/tls", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("TLS name-only update status = %d, body = %s", response.Code, response.Body.String())
	}
	snapshot, err := database.GetConfiguration(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Configuration.Network.ManagedTLS; got == nil || got.CertificateName != "platform-origin" || got.CertificateFile != "/etc/nginx/ssl/platform-origin-example.pem" || got.PrivateKeyFile != "/etc/nginx/ssl/platform-origin-example.key" {
		t.Fatalf("managed TLS name-only configuration was not persisted: %#v", got)
	}
}

func TestConfigurationBusyIsTypedConflict(t *testing.T) {
	response := httptest.NewRecorder()
	h := configurationHandlers{}
	h.handleConfigError(response, store.ErrConfigurationBusy)
	if response.Code != http.StatusConflict {
		t.Fatalf("busy status = %d, want 409", response.Code)
	}
	if strings.Contains(response.Body.String(), "project configuration operation is busy") {
		t.Fatalf("busy response leaked internal sentinel: %s", response.Body.String())
	}
}

func TestDecodeRawRejectsTrailingJSON(t *testing.T) {
	var value map[string]any
	err := decodeRaw([]byte(`{"services":{}} {"ignored":true}`), &value)
	if err == nil {
		t.Fatalf("decodeRaw trailing value error = %v", err)
	}
}

func TestConfigurationPatchRejectsUnknownAndTrailingJSON(t *testing.T) {
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(nil, nil)})
	for name, body := range map[string]string{
		"unknown field":  `{"value":{},"ignored":true}`,
		"trailing value": `{"value":{}} {"ignored":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPatch, "/api/projects/bee/configuration/general", strings.NewReader(body))
			mux.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s; want 400", response.Code, response.Body.String())
			}
		})
	}
}

func TestConfigurationPatchNotFoundUsesProjectNotFound(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(database, operation.NewService(database, func() string { return "op" }, time.Now))})
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPatch, "/api/projects/missing/configuration/general", strings.NewReader(`{"value":{"domain":"missing.example.com","siteUrl":"https://missing.example.com","supabaseVersion":"self-hosted/v0.8.0"}}`))
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "PROJECT_NOT_FOUND") {
		t.Fatalf("status/body = %d/%s; want 404 PROJECT_NOT_FOUND", response.Code, response.Body.String())
	}
}

func TestMergeSMTPPatchRetainsUntouchedConfiguredOAuthSecret(t *testing.T) {
	base := contracts.AuthConfig{
		SMTP: contracts.SMTPConfig{PasswordSet: true, Password: contracts.SecretInput{Action: "replace", Value: "smtp-new"}},
		OAuth: map[string]contracts.OAuthProviderConfig{
			"google": {Enabled: true, SecretSet: true, Secret: contracts.SecretInput{Action: ""}},
		},
	}
	incoming := contracts.SMTPConfig{Enabled: true, Host: "smtp.example.com", Port: 587, Username: "mailer", PasswordSet: true, Password: contracts.SecretInput{Action: "retain"}, SenderEmail: "bee@example.com"}
	merged := mergeSMTPAuthPatch(base, incoming)
	if merged.SMTP.Password.Action != "retain" {
		t.Fatalf("SMTP action = %q, want retain", merged.SMTP.Password.Action)
	}
	if merged.OAuth["google"].Secret.Action != "retain" {
		t.Fatalf("untouched OAuth action = %q, want retain", merged.OAuth["google"].Secret.Action)
	}
}

func TestMergeOAuthPatchRetainsUntouchedConfiguredSMTPSecret(t *testing.T) {
	base := contracts.AuthConfig{
		SMTP: contracts.SMTPConfig{Enabled: true, PasswordSet: true, Password: contracts.SecretInput{Action: ""}},
		OAuth: map[string]contracts.OAuthProviderConfig{
			"google": {Enabled: true, SecretSet: true, Secret: contracts.SecretInput{Action: "replace", Value: "oauth-new"}},
		},
	}
	incoming := contracts.OAuthProviderConfig{Enabled: true, ClientID: "client", SecretSet: true, Secret: contracts.SecretInput{Action: "retain"}}
	merged := mergeOAuthAuthPatch(base, "google", incoming)
	if merged.SMTP.Password.Action != "retain" {
		t.Fatalf("untouched SMTP action = %q, want retain", merged.SMTP.Password.Action)
	}
	if merged.OAuth["google"].Secret.Action != "retain" {
		t.Fatalf("OAuth action = %q, want retain", merged.OAuth["google"].Secret.Action)
	}
}

func TestOAuthPatchWithNewProviderRetainsConfiguredSMTPAndReplacesSecret(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cipher, err := managersecrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "mailer.example.com", SiteURL: "https://mailer.example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	cfg.Auth.SMTP = contracts.SMTPConfig{Enabled: true, Host: "smtp.example.com", Port: 587, Username: "mailer", PasswordSet: true, SenderEmail: "mailer@example.com", SenderName: "Mailer"}
	proj := contracts.Project{ID: "mailer", Name: "Mailer", Slug: "mailer", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), proj, cfg); err != nil {
		t.Fatal(err)
	}
	smtp, _ := cipher.Encrypt(proj.ID, "smtp.password", []byte("smtp-old"))
	if err := database.PutSecret(context.Background(), proj.ID, "smtp.password", smtp); err != nil {
		t.Fatal(err)
	}
	manager := configuration.NewOrchestrator(database, operation.NewService(database, func() string { return "oauth-http-op" }, time.Now), cipher)
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: manager})
	body := strings.NewReader(`{"value":{"enabled":true,"clientId":"google-client","secretSet":true,"secret":{"value":"google-secret"},"fields":{}}}`)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/mailer/configuration/oauth/google", body))
	if response.Code != http.StatusAccepted {
		t.Fatalf("OAuth PATCH status = %d, body = %s", response.Code, response.Body.String())
	}
	stored, err := database.GetSecret(context.Background(), proj.ID, "smtp.password")
	if err != nil {
		t.Fatalf("SMTP secret disappeared: %v", err)
	}
	if plain, _ := cipher.Decrypt(proj.ID, "smtp.password", stored); string(plain) != "smtp-old" {
		t.Fatalf("SMTP secret = %q, want retained", plain)
	}
	if _, err := database.GetSecret(context.Background(), proj.ID, "oauth.google.secret"); err != nil {
		t.Fatalf("Google replacement not stored: %v", err)
	}
}

func TestConfigurationHTTPCaptchaPatch(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), project, cfg); err != nil {
		t.Fatal(err)
	}
	operations := operation.NewService(database, func() string { return "captcha-op" }, time.Now)
	cipher, err := managersecrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	manager := configuration.NewOrchestrator(database, operations, cipher)
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: manager})
	body := strings.NewReader(`{"value":{"enabled":true,"siteKey":"public","provider":"turnstile","secret":{"action":"replace","value":"never-echo-this"}}}`)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/bee/configuration/captcha", body))
	if response.Code != http.StatusAccepted {
		t.Fatalf("CAPTCHA PATCH status = %d, body = %s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/bee/configuration", nil))
	if response.Code != 200 || strings.Contains(response.Body.String(), "never-echo-this") || !strings.Contains(response.Body.String(), `"provider":"turnstile"`) {
		t.Fatal("wrong CAPTCHA projection")
	}
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/bee/configuration/captcha/test", strings.NewReader(`{"revision":1,"token":"test-response"}`)))
	if response.Code != 409 || strings.Contains(response.Body.String(), "test-response") {
		t.Fatal("stale CAPTCHA test not rejected", response.Code)
	}
}
