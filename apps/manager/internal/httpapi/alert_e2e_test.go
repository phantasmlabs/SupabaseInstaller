package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/secrets"
)

func TestAlertAccessHTTPS(t *testing.T) {
	db := deploymentDatabase(t)
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var tick atomic.Int64
	tick.Store(time.Now().Unix())
	now := func() time.Time { return time.Unix(tick.Load(), 0) }
	svc := auth.NewService(db, auth.NewPasswordHasher(auth.DefaultParams), rand.Reader, now).WithCipher(cipher)
	id := "ha.k3s-" + strings.Repeat("a", 32)
	if _, e := db.DB().Exec("INSERT INTO k3s_social_bindings VALUES(?,randomblob(32))", id); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewUnstartedServer(nil)
	origin := "https://" + server.Listener.Addr().String()
	opts := RouterOptions{ClusterAudit: db, ClusterNotifications: true, ProjectServersSocket: "/absent.sock", Auth: AuthOptions{Service: svc, SecureCookies: true, PublicOrigin: origin, k3sSocial: map[string]string{"id": id, "cluster": "cluster", "name": "shop", "namespace": "lab"}}}
	server.Config.Handler = NewRouter(opts)
	server.StartTLS()
	defer server.Close()
	type session struct {
		client http.Client
		csrf   string
	}
	newSession := func() *session {
		c := *server.Client()
		c.Jar, _ = cookiejar.New(nil)
		return &session{client: c}
	}
	type fields = map[string]any
	request := func(s *session, path string, body fields, status int) []byte {
		t.Helper()
		method := "GET"
		if body != nil {
			method = "POST"
		}
		data, _ := json.Marshal(body)
		req, e := http.NewRequest(method, origin+"/api/"+path, bytes.NewReader(data))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("X-CSRF-Token", s.csrf)
		req.Header.Set("Content-Type", "application/json")
		res, e := s.client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		raw, e := io.ReadAll(res.Body)
		if e != nil || res.StatusCode != status {
			t.Fatalf("%s %s: got %d want %d", method, path, res.StatusCode, status)
		}
		if path == "session" && status == 201 {
			var out struct{ CSRFToken string }
			if json.Unmarshal(raw, &out) != nil || out.CSRFToken == "" {
				t.Fatal("no csrf")
			}
			s.csrf = out.CSRFToken
		}
		return raw
	}
	fresh := func(seed string) string {
		tick.Add(30)
		v, e := totp.GenerateCode(seed, now())
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	login := func(name, pw, code string, status int) *session {
		t.Helper()
		s := newSession()
		request(s, "session", fields{"username": name, "password": pw, "code": code}, status)
		return s
	}
	enroll := func(s *session, pw, replacement string) (string, string) {
		var out struct{ Value string }
		if json.Unmarshal(request(s, "access", fields{"action": "enroll", "password": pw}, 200), &out) != nil || out.Value == "" {
			t.Fatal("seed")
		}
		seed := out.Value
		if json.Unmarshal(request(s, "access", fields{"action": "confirm", "password": pw, "newPassword": replacement, "code": fresh(seed)}, 200), &out) != nil || len(out.Value) != 32 {
			t.Fatal("recovery")
		}
		request(s, "access", nil, 401)
		return seed, out.Value
	}
	const pass = "manager demo passphrase"
	const initial = "temporary reader passphrase"
	const changed = "replacement reader passphrase"
	request(newSession(), "setup", fields{"username": "admin", "password": pass}, 201)
	a := login("admin", pass, "", 201)
	request(a, "alert-settings", nil, 403)
	key, rescue := enroll(a, pass, "")
	login("admin", pass, "", 401)
	otp := fresh(key)
	a = login("admin", pass, otp, 201)
	settings := fields{"action": "save", "policy": alertPolicy{Latency: 1, Queue: 10, Connections: 1}, "password": pass, "code": otp}
	request(a, "alert-settings", settings, 403)
	settings["code"] = fresh(key)
	request(a, "alert-settings", settings, 200)
	settings["code"] = fresh(key)
	request(a, "alert-settings", settings, 409)
	settings["action"] = "test"
	settings["policy"] = alertPolicy{Revision: 1}
	settings["code"] = fresh(key)
	request(a, "alert-settings", settings, 200)
	if !bytes.Contains(request(a, "alert-settings", nil, 200), []byte(`"pending":1`)) {
		t.Fatal("missing test notification")
	}
	revision := 0
	role := func(action, role string) {
		request(a, "access", fields{"action": action, "project": id, "revision": revision, "username": "reader", "role": role, "newPassword": initial, "password": pass, "code": fresh(key)}, 200)
		if action != "create" {
			revision++
		}
	}
	role("create", "viewer")
	v := login("reader", initial, "", 201)
	request(v, "observer", nil, 403)
	second, _ := enroll(v, initial, changed)
	login("reader", initial, fresh(second), 401)
	v = login("reader", changed, fresh(second), 201)
	request(v, "observer?view=audit", nil, 403)
	request(v, "alert-settings", settings, 403)
	request(v, "projects/"+id+"/servers", fields{"action": "scalingStatus"}, 403)
	role("role", "auditor")
	request(v, "observer", nil, 401)
	role("grant", "auditor")
	v = login("reader", changed, fresh(second), 201)
	audit := string(request(v, "observer?view=audit&download=1", nil, 200))
	if !strings.Contains(audit, "alerts.save") || strings.Contains(audit, key) || strings.Contains(audit, pass) {
		t.Fatal("unsafe audit")
	}
	request(v, "alert-settings", nil, 403)
	role("role", "disabled")
	request(v, "observer?view=audit", nil, 401)
	login("reader", changed, fresh(second), 401)
	request(login("admin", pass, rescue, 201), "alert-settings", nil, 403)
	tick.Add(30)
	login("admin", pass, rescue, 401)

	signed := make(chan string, 8)
	signing := bytes.Repeat([]byte{7}, 32)
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, signing)
		mac.Write(data)
		var msg struct {
			Event   auditEvent
			Project string
		}
		if !hmac.Equal([]byte("sha256="+hex.EncodeToString(mac.Sum(nil))), []byte(r.Header.Get("X-SBI-Signature"))) || json.Unmarshal(data, &msg) != nil || msg.Project != id || msg.Event.ID != r.Header.Get("Idempotency-Key") {
			t.Error("invalid delivery")
		}
		signed <- msg.Event.Outcome
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	m := monitor{opts, receiver.URL, signing, receiver.Client()}
	ctx := context.WithValue(t.Context(), eventKey{}, &observation{notify: true, db: db, project: id})
	h := &clusterHealth{At: time.Now().Unix(), Operations: &liveOperations{}}
	for _, signals := range []map[string]float64{{"realtimeConnections": 2}, nil, {"realtimeConnections": 0}} {
		h.Operations.Signals = signals
		if e := businessAlerts(ctx, db, id, h); e != nil {
			t.Fatal(e)
		}
		if e := m.deliver(ctx); e != nil {
			t.Fatal(e)
		}
		if signals == nil && len(signed) != 2 {
			t.Fatal("missing sample cleared active alarm")
		}
	}
	if len(signed) != 3 || <-signed != "test" || <-signed != "alert" || <-signed != "cleared" {
		t.Fatal("wrong delivery sequence")
	}
}
