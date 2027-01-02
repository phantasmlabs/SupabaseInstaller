package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/social"
)

func TestK3sSocialManagement(t *testing.T) {
	db := deploymentDatabase(t)
	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	hash := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	options := RouterOptions{Auth: AuthOptions{Service: auth.NewService(db, hash, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin}}
	const route = "/api/elastic/auth/social"
	noBinding := nodeHTTPClient{handler: NewRouter(options)}
	noBinding.request(t, "GET", route, nil, 404, "")
	dir := t.TempDir()
	token := filepath.Join(dir, "service")
	binding := filepath.Join(dir, "binding.json")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const operation = "0123456789abcdef0123456789abcdef"
	const id = "ha.k3s-" + operation
	const path = route + "/wechat?project=" + id
	role := "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"role":"service_role","exp":4110000000}`)) + ".signature"
	write(token, role)
	project := map[string]string{"name": "shop", "namespace": "lab", "operation": operation, "cluster": "aba223b0-bb40-4000-980f-3d7229fa2a1b", "api": "https://api.example.test", "site": "https://site.example.test", "authIP": "10.43.0.13", "tokenFile": token}
	load := func(allowed bool) *authadmin.Service {
		t.Helper()
		data, _ := json.Marshal(project)
		write(binding, string(data))
		s := authadmin.New(db, cipher, nil, nil)
		s.SocialOrigin = "https://login.example.test"
		s.SocialReady = func(_ context.Context) int { return 1 }
		if err := s.BindK3sSocial(t.Context(), binding); (err == nil) != allowed {
			t.Fatalf("expected binding allowed=%v, got %v", allowed, err)
		}
		return s
	}
	service := load(true)
	options.Projects.AuthAdmin = service
	handler := NewRouter(options)
	anon := nodeHTTPClient{handler: handler, origin: nodeTestOrigin}
	anon.request(t, "GET", route, nil, 401, "UNAUTHENTICATED")
	anon.request(t, "PUT", path, nil, 403, "INVALID_CSRF")
	client := authenticatedHTTPClient(t, handler)
	client.request(t, "GET", "/api/projects/"+id+"/auth/social/wechat", nil, 404, "")
	client.request(t, "PUT", route+"/wechat?project=other", "{}", 409, "K3S_PROJECT_CHANGED")
	client.request(t, "GET", route+"/wechat", nil, 409, "K3S_PROJECT_CHANGED")
	metadata := client.request(t, "GET", route, nil, 200, "")
	if metadata.Header().Get("Cache-Control") != "no-store" || strings.Contains(metadata.Body.String(), "tokenFile") || strings.Contains(metadata.Body.String(), "10.43.") {
		t.Fatal("exposed private binding")
	}
	draft := `{"appId":"wx12345678","appSecret":"fake-secret","enabled":false}`
	saved := client.request(t, "PUT", path, draft, 200, "")
	if strings.Contains(saved.Body.String(), "fake-secret") || !strings.Contains(saved.Body.String(), "/wechat/"+id+"/callback") || !strings.Contains(saved.Body.String(), `"gateway":"degraded"`) {
		t.Fatal("unsafe or incomplete draft")
	}
	client.request(t, "PUT", path, draft, 409, "STALE_PROVIDER")
	if !strings.Contains(client.request(t, "GET", "/api/session", nil, 200, "").Body.String(), `"k3sSocial":`) {
		t.Fatal("session binding missing")
	}
	t.Run("bound project commands require their own Worker", func(t *testing.T) {
		opts := options
		opts.Nodes = &nodes.Service{}
		opts.ClusterAudit = db
		opts.ProjectServersSocket = filepath.Join(dir, "control.sock")
		opts.ProjectInventory = operation
		admin := client
		admin.handler = NewRouter(opts)
		var session struct {
			ProjectCommands *bool  `json:"projectCommands"`
			ProjectServers  bool   `json:"projectServers"`
			CSRFToken       string `json:"csrfToken"`
		}
		response := admin.request(t, "GET", "/api/session", nil, 200, "")
		if json.Unmarshal(response.Body.Bytes(), &session) != nil || session.ProjectCommands == nil ||
			*session.ProjectCommands || !session.ProjectServers {
			t.Fatal("standard control should not advertise legacy commands")
		}
		admin.csrf = session.CSRFToken
		base := "/api/projects/" + id
		admin.request(t, "GET", base+"/services", nil, 404, "")
		admin.request(t, "GET", base+"/backups", nil, 404, "")
		admin.request(t, "POST", base+"/backups", "{}", 404, "")
		admin.request(t, "GET", "/api/ha/preflight", nil, 404, "")
		admin.request(t, "POST", "/api/ha/reservations", "{}", 404, "")
		opts.ProjectInventory = ""
		opts.ClusterSocketDir = dir
		admin.handler = NewRouter(opts)
		if !strings.Contains(admin.request(t, "GET", "/api/session", nil, 200, "").Body.String(), `"projectCommands":true`) {
			t.Fatal("missing command capability")
		}
		// A configured but offline command Worker is an error, never an
		// empty backup list or a fallback to the standard control socket.
		for _, path := range []string{"/services", "/backups"} {
			admin.request(t, "GET", base+path, nil, 503, "CLUSTER_UNAVAILABLE")
		}
	})
	if err := service.RecordSocialEvent(t.Context(), social.AuditEvent{Project: id, Provider: "wechat", Stage: "/callback", Result: "ok", Elapsed: 6}); err != nil {
		t.Fatal(err)
	}
	project["authIP"] = "10.43.1.10"
	reopened := load(true)
	reopened.K3sSingleGateway = true
	cfg, err := reopened.SocialConfig(t.Context(), id, "wechat")
	if err != nil || cfg.AppSecret != "fake-secret" || cfg.Enabled {
		t.Fatal("encrypted draft did not survive restart")
	}
	status, err := reopened.Social(t.Context(), id, "wechat", nil)
	if err != nil || len(status.Activity) != 1 || status.Gateway != "ready" {
		t.Fatal("activity isolation failed")
	}
	if _, err = reopened.SocialConfig(t.Context(), id+"0", "wechat"); err == nil {
		t.Fatal("accepted wrong project")
	}
	for key, value := range map[string]string{"site": "https://changed.example.test", "cluster": "aca223b0-bb40-4000-980f-3d7229fa2a1b", "authIP": "1.2.3.4", "namespace": "other", "name": "other", "api": "http://untrusted.example.com", "unexpected": "key"} {
		old, ok := project[key]
		project[key] = value
		load(false)
		if ok {
			project[key] = old
		} else {
			delete(project, key)
		}
	}
	write(token, role+"changed")
	load(false)
}
