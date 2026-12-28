package authadmin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/socialstate"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

type k3sAuthTransport func(*http.Request) (*http.Response, error)

func (f k3sAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestK3sPrivateBridgeIsolationAndRecovery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{15}, 32))
	ledger, err := socialstate.Open(filepath.Join(root, "grants.db"), cipher)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	s := New(db, cipher, nil, nil)
	s.SocialOrigin = "https://login.example.test"
	s.k3s = &k3sConnection{binding: k3sBinding{Operation: strings.Repeat("b", 32), API: "https://api.example.test", AuthIP: "10.43.10.5"}, token: []byte("service"), client: &http.Client{}}
	id := s.K3sID()
	if err := db.BindK3sSocial(ctx, id, s.k3s.fingerprint[:]); err != nil {
		t.Fatal(err)
	}

	// The legacy project is active on the same Manager and has valid credentials.
	cfg := contracts.ProjectConfiguration{Revision: 1, General: contracts.GeneralConfig{Domain: "old.example.test"}, Services: contracts.Services{Auth: true}, Network: contracts.NetworkConfig{APIPort: 8001}}
	p := contracts.Project{ID: "old", Name: "Old", Slug: "old", Domain: cfg.General.Domain, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := db.CreateProject(ctx, p, cfg); err != nil {
		t.Fatal(err)
	}
	old := social.Config{Provider: "wechat", Generation: "legacy", AppSecret: "old-secret", Enabled: true, Base: s.socialBase(p.ID, "wechat", p.Domain), Redirect: callback(p.Domain)}
	if err := s.saveSocial(ctx, p.ID, old); err != nil {
		t.Fatal(err)
	}
	if current, err := s.SocialConfig(ctx, p.ID, "wechat"); err != nil || !current.Enabled {
		t.Fatal("legacy configuration unavailable")
	}

	var remote map[string]any
	offline := false
	writes, reads := 0, 0
	s.k3s.client.Transport = k3sAuthTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "10.43.10.5:9999" || r.Header.Get("Authorization") != "Bearer service" || r.Header.Get("apikey") != "service" {
			t.Fatal("unexpected destination or admin credentials")
		}
		if r.Method == "GET" {
			reads++
		} else {
			writes++
		}
		if offline {
			return nil, io.ErrUnexpectedEOF
		}
		if r.Method == "GET" && remote == nil {
			return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
		}
		if r.Method != "GET" {
			if err := json.NewDecoder(r.Body).Decode(&remote); err != nil {
				t.Fatal(err)
			}
		}
		data, _ := json.Marshal(remote)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	in := SocialInput{SocialCredentials: contracts.SocialCredentials{AppID: "wx12345678", AppSecret: "mock-secret"}, Enabled: true}
	status, err := s.Social(ctx, id, "wechat", &in)
	if err != nil || !status.Enabled || writes != 1 {
		t.Fatal("failed to register", err)
	}
	for _, drift := range []bool{true, false} {
		remote["enabled"] = !drift
		current, err := s.Social(ctx, id, "wechat", nil)
		if err != nil || current.NeedsSync != drift || (current.LoginURL == "") != drift ||
			current.Revision != status.Revision || writes != 1 {
			t.Fatalf("readback did not reflect the bound writer, drift=%t: %v", drift, err)
		}
	}
	c, err := s.SocialConfig(ctx, id, "wechat")
	if err != nil {
		t.Fatal(err)
	}
	handler := s.SocialBridge(ledger)
	request := func(method, path, scope string, body any, want int) []byte {
		t.Helper()
		data, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("X-Callback-Scope", scope)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: got %d, want %d", path, w.Code, want)
		}
		return w.Body.Bytes()
	}
	request("GET", "/config/wechat/"+id, "", nil, 200)
	request("GET", "/config/wechat/old", "", nil, 404)
	request("GET", "/config/wechat/"+id+"1", "", nil, 404)
	scopeInput, _ := json.Marshal([]string{id, c.Provider, c.ClientID, c.Generation, c.Redirect, c.Base, "/callback"})
	sum := sha256.Sum256(scopeInput)
	scope := hex.EncodeToString(sum[:])
	probe := "/callback-ready/wechat/" + id
	before := reads
	request("GET", probe, "stale", nil, 409)
	offline = true
	request("GET", probe, scope, nil, 503)
	offline = false
	request("GET", probe, scope, nil, 204)
	remote["client_id"] = "replacement"
	request("GET", probe, scope, nil, 503)
	remote["client_id"] = c.ClientID
	if writes != 1 || reads != before+3 {
		t.Fatal("callback recovery must only read through the verified writer route")
	}

	event := social.AuditEvent{Project: "old", Provider: "wechat", Stage: "/callback", Result: "ok", Elapsed: 5}
	request("POST", "/audit", "", event, 503)
	event.Project = id
	request("POST", "/audit", "", event, 204)
	if events, err := s.socialActivity(ctx, id, "wechat"); err != nil || len(events) != 1 || events[0].Result != "ok" {
		t.Fatal("missing event")
	}
	if events, err := s.socialActivity(ctx, p.ID, "wechat"); err != nil || len(events) != 0 {
		t.Fatal("foreign event")
	}

	// A known legacy scope and ticket cannot be consumed through the K3s bridge.
	key, err := ledger.Issue(ctx, scope, "legacy", time.Minute)
	if err != nil || key == "" {
		t.Fatal(err)
	}
	take := func(ticket string) string {
		data := request("POST", "/grants/take", "", map[string]any{"Scope": scope, "Value": ticket}, 200)
		var out string
		if json.Unmarshal(data, &out) != nil {
			t.Fatal("invalid grant response")
		}
		return out
	}
	if take(key) != "" {
		t.Fatal("foreign grant exposed")
	}
	if value, err := ledger.Take(ctx, scope, key); err != nil || value != "legacy" {
		t.Fatal("lost original grant")
	}
	data := request("POST", "/grants/issue", "", map[string]any{"Scope": scope, "Value": "test", "TTL": time.Minute}, 200)
	if json.Unmarshal(data, &key) != nil || key == "" {
		t.Fatal("grant not issued")
	}
	handler = s.SocialBridge(ledger)
	if take(key) != "test" || take(key) != "" {
		t.Fatal("grant replay or loss")
	}
	in.Revision = status.Revision
	in.Enabled = false
	if _, err := s.Social(ctx, id, "wechat", &in); err != nil {
		t.Fatal(err)
	}
	request("GET", probe, scope, nil, 409)
	request("GET", "/config/wechat/"+id, "", nil, 404)
}

func TestBoundClusterDirectory(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, nil, nil, nil)
	s.k3s = &k3sConnection{binding: k3sBinding{Operation: strings.Repeat("c", 32), AuthIP: "10.43.10.5"}, token: []byte("key"), client: &http.Client{}}
	id := s.K3sID()
	ctx := t.Context()
	if err = db.BindK3sSocial(ctx, id, s.k3s.fingerprint[:]); err != nil {
		t.Fatal(err)
	}
	var calls []string
	s.k3s.client.Transport = k3sAuthTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "10.43.10.5:9999" || r.Header.Get("Authorization") != "Bearer key" {
			t.Fatal("wrong destination")
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		body := `{"id":"user"}`
		if r.Method == "GET" {
			body = `{"users":[{"id":"user"}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if _, err = s.CreateUser(ctx, id, CreateUserInput{Email: "example@example.test", Password: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.InviteUser(ctx, id, InviteUserInput{Email: "other@example.test"}); err != nil {
		t.Fatal(err)
	}
	if users, err := s.ListUsers(ctx, id, ""); err != nil || len(users) != 1 {
		t.Fatal(err)
	}
	if _, err = s.ListUsers(ctx, id+"1", ""); err == nil {
		t.Fatal("foreign project")
	}
	if strings.Join(calls, ",") != "POST /admin/users,POST /invite,GET /admin/users" {
		t.Fatal(calls)
	}
}

func TestSixClusterSocialDraftsSurviveRestart(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "manager.db")
	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{31}, 32))
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&platform.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	channels := []string{"wechat", "weibo", "alipay", "taobao", "douyin", "tiktok"}
	for pass := 0; pass < 2; pass++ {
		db, err := store.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		s := New(db, cipher, nil, nil)
		s.SocialOrigin = "https://login.example.test"
		s.k3s = &k3sConnection{binding: k3sBinding{Operation: strings.Repeat("a", 32), API: "https://api.example.test", AuthIP: "10.43.0.2"}, token: []byte("fixture"), client: &http.Client{}}
		id := s.K3sID()
		if err = db.BindK3sSocial(ctx, id, s.k3s.fingerprint[:]); err != nil {
			t.Fatal(err)
		}
		for _, channel := range channels {
			creds := contracts.SocialCredentials{AppID: "1234567890123456", AppSecret: "test-secret-" + channel}
			if channel == "wechat" {
				creds.AppID = "wx1234567890"
			}
			if channel == "alipay" {
				creds.AppSecret = base64.StdEncoding.EncodeToString(x509.MarshalPKCS1PrivateKey(private))
				creds.PublicKey = base64.StdEncoding.EncodeToString(pub)
			}
			var input *SocialInput
			if pass == 0 {
				input = &SocialInput{SocialCredentials: creds}
			}
			status, err := s.Social(ctx, id, channel, input)
			if err != nil || status.Enabled || !status.SecretSet || status.AppID != creds.AppID || !strings.Contains(status.Callback, "/"+channel+"/") {
				t.Fatalf("%s pass %d: %v", channel, pass, err)
			}
			raw, _ := json.Marshal(status)
			if bytes.Contains(raw, []byte(creds.AppSecret)) {
				t.Fatal("unexpected secret")
			}
			stored, err := s.SocialConfig(ctx, id, channel)
			if err != nil || stored.AppSecret != creds.AppSecret {
				t.Fatalf("draft mismatch for %s", channel)
			}
		}
		db.Close()
	}
}
