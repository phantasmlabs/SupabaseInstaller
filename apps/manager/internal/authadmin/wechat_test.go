package authadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

func TestWeChatSync(t *testing.T) {
	t.Run("dedicated", func(t *testing.T) { testWeChatSync(t, false) })
	t.Run("project", func(t *testing.T) { testWeChatSync(t, true) })
}
func testWeChatSync(t *testing.T, project bool) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{9}, 32))
	cfg := contracts.ProjectConfiguration{Revision: 1, General: contracts.GeneralConfig{Domain: "bee.example.com"}, Services: contracts.Services{Auth: true}, Network: contracts.NetworkConfig{APIPort: 8001}}
	p := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: cfg.General.Domain, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err = db.CreateProject(ctx, p, cfg); err != nil {
		t.Fatal(err)
	}
	env, _ := cipher.Encrypt(p.ID, "service-role-key", []byte("admin"))
	if err = db.PutSecret(ctx, p.ID, "service-role-key", env); err != nil {
		t.Fatal(err)
	}
	var remote map[string]any
	badRead := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "admin" {
			w.WriteHeader(401)
			return
		}
		if r.Method == "POST" {
			if r.URL.Path != providerPath || remote != nil {
				w.WriteHeader(409)
				return
			}
		} else if r.URL.Path != providerPath+"/custom:wechat" || remote == nil {
			w.WriteHeader(404)
			return
		}
		if r.Method != "GET" {
			if err := json.NewDecoder(r.Body).Decode(&remote); err != nil {
				t.Error(err)
			}
			if badRead {
				remote["email_optional"] = false
				badRead = false
			}
		}
		_ = json.NewEncoder(w).Encode(remote)
	}))
	defer server.Close()
	s := New(db, cipher, server.Client(), func(contracts.NetworkConfig) string { return server.URL })
	base := "https://login.example.com/wechat/bee"
	if project {
		s.ProjectSocial = true
		base = "https://bee.example.com/oauth/v1/wechat"
	} else {
		s.SocialOrigin = "https://login.example.com"
	}
	in := SocialInput{SocialCredentials: contracts.SocialCredentials{AppID: "wx12345678", AppSecret: "initial-secret"}, Enabled: true}
	for _, name := range []string{"wechat", "weibo", "alipay", "taobao", "douyin", "tiktok"} {
		draft, e := s.Social(ctx, p.ID, name, nil)
		if project && draft.Callback != "https://bee.example.com/oauth/v1/"+name+"/callback" {
			t.Fatal(draft.Callback)
		}
		if e != nil || draft.ProjectURL != "https://bee.example.com" || draft.LoginURL != "" {
			t.Fatalf("unexpected draft for %s: %v", name, e)
		}
	}
	status, err := s.Social(ctx, p.ID, "wechat", &in)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(status)
	if bytes.Contains(data, []byte(in.AppSecret)) || !status.Enabled || !status.SecretSet || status.Callback != base+"/callback" || remote["authorization_url"] != base+"/authorize" || remote["token_url"] != base+"/token" || remote["userinfo_url"] != base+"/userinfo" || remote["client_secret"] == in.AppSecret {
		t.Fatalf("unexpected settings %s", data)
	}
	if project {
		bridge := s.SocialBridge(nil)
		for key, expected := range map[string]int{"domain:bee.example.com": 200, "domain:other.example.com": 404, "bee": 404} {
			w := httptest.NewRecorder()
			bridge.ServeHTTP(w, httptest.NewRequest("GET", "/config/wechat/"+key, nil))
			if w.Code != expected {
				t.Fatalf("%s: %d", key, w.Code)
			}
			if expected == 200 {
				var cfg social.Config
				if json.Unmarshal(w.Body.Bytes(), &cfg) != nil || cfg.ProjectID != p.ID || cfg.Redirect != "https://bee.example.com/auth/v1/callback" {
					t.Fatal("wrong project binding")
				}
			}
		}
	}
	if _, err = s.Social(ctx, p.ID, "wechat", &in); err == nil {
		t.Fatal("accepted stale update")
	}
	in.Revision = status.Revision
	in.AppSecret = "replacement"
	badRead = true
	if _, err = s.Social(ctx, p.ID, "wechat", &in); err == nil {
		t.Fatal("accepted mismatch")
	}
	c, err := s.SocialConfig(ctx, p.ID, "wechat")
	if err != nil || c.AppSecret != "initial-secret" || remote["email_optional"] != true {
		t.Fatal("rollback failed")
	}
	status, err = s.Social(ctx, p.ID, "wechat", &in)
	if err != nil {
		t.Fatal(err)
	}
	in.Revision = status.Revision
	in.Enabled = false
	in.AppSecret = ""
	status, err = s.Social(ctx, p.ID, "wechat", &in)
	if err != nil || status.Enabled || remote["enabled"] != false {
		t.Fatal("disable failed", err)
	}
	c, err = s.SocialConfig(ctx, p.ID, "wechat")
	if err != nil || c.AppSecret != "replacement" {
		t.Fatal("lost replacement")
	}
	in.Revision = status.Revision
	remote["client_id"] = "external"
	if _, err = s.Social(ctx, p.ID, "wechat", &in); err == nil {
		t.Fatal("overwrote external provider")
	}
}

func TestSocialAuditIsolation(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service := New(db, nil, nil, nil)
	p := contracts.Project{ID: "bee", Slug: "bee", Name: "Bee", Domain: "bee.example.com", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err = db.CreateProject(ctx, p, contracts.ProjectConfiguration{Revision: 1, General: contracts.GeneralConfig{Domain: p.Domain}}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB().Exec("INSERT INTO social_login VALUES('bee','social:wechat',1,x'01',x'02')"); err != nil {
		t.Fatal(err)
	}
	event := social.AuditEvent{Project: "bee", Provider: "wechat", Stage: "/callback", Result: "denied", Elapsed: 42}
	if err = service.RecordSocialEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	events, err := service.socialActivity(ctx, "bee", "wechat")
	if err != nil || len(events) != 1 || events[0].Result != "denied" {
		t.Fatal(events, err)
	}
	for _, pair := range [][2]string{{"other", "wechat"}, {"bee", "weibo"}, {"ha.bee", "wechat"}} {
		list, err := service.socialActivity(ctx, pair[0], pair[1])
		if err != nil || len(list) != 0 {
			t.Fatal("event crossed scope")
		}
	}
	event.Result = "untrusted raw detail"
	if service.RecordSocialEvent(ctx, event) == nil {
		t.Fatal("arbitrary data accepted")
	}
	if _, err = db.DB().Exec("DELETE FROM social_login WHERE project_id='bee'"); err != nil {
		t.Fatal(err)
	}
	if events, err = service.socialActivity(ctx, "bee", "wechat"); err != nil || len(events) != 0 {
		t.Fatal("orphan events")
	}
}
