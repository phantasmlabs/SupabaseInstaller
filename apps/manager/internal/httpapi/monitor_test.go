package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
)

func TestMonitorUnattendedRetryAndRecovery(t *testing.T) {
	_, db, _ := newNodeHTTPClient(t)
	id := "ha.k3s-" + strings.Repeat("a", 32)
	key := []byte(strings.Repeat("k", 32))
	var seen []string
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, key)
		mac.Write(data)
		var msg struct {
			Project string
			Event   auditEvent
		}
		if !hmac.Equal([]byte(r.Header.Get("X-SBI-Signature")), []byte("sha256="+hex.EncodeToString(mac.Sum(nil)))) ||
			json.Unmarshal(data, &msg) != nil || msg.Project != id || msg.Event.ID == "" || r.Header.Get("Idempotency-Key") != msg.Event.ID ||
			strings.Contains(string(data), "sock") {
			t.Error("invalid signed alert")
		}
		seen = append(seen, msg.Event.ID+msg.Event.Outcome)
		if len(seen) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	m := monitor{RouterOptions{ClusterAudit: db, ProjectServersSocket: "/absent.sock", Auth: AuthOptions{k3sSocial: map[string]string{"id": id, "cluster": "cluster"}}}, receiver.URL, key, receiver.Client()}
	ctx := t.Context()
	m.poll(ctx)
	m.poll(ctx)
	if m.deliver(ctx) == nil {
		t.Fatal("failure not retained")
	}
	if _, e := db.DB().Exec("UPDATE alert_outbox SET due=0"); e != nil {
		t.Fatal(e)
	}
	if e := m.deliver(ctx); e != nil {
		t.Fatal(e)
	}
	c := context.WithValue(ctx, eventKey{}, &observation{notify: true, db: db, project: id})
	if e := alarms(c, "health.probe", time.Now().Unix(), nil); e != nil {
		t.Fatal(e)
	}
	if e := m.deliver(ctx); e != nil {
		t.Fatal(e)
	}
	if len(seen) != 4 || seen[0] != seen[1] || !strings.HasSuffix(seen[3], "cleared") {
		t.Fatal("duplicate or lost transition", seen)
	}
}
func TestObserverCannotReachAdminRoutes(t *testing.T) {
	c, db, cipher := newNodeHTTPClient(t)
	id := "ha.k3s-" + strings.Repeat("a", 32)
	service := auth.NewService(db, auth.NewPasswordHasher(auth.DefaultParams), rand.Reader, time.Now).WithCipher(cipher)
	opts := RouterOptions{ClusterAudit: db, ProjectServersSocket: "/absent.sock", Auth: AuthOptions{Service: service, PublicOrigin: nodeTestOrigin, k3sSocial: map[string]string{"id": id, "cluster": "cluster", "name": "shop", "namespace": "lab"}}}
	c.handler = NewRouter(opts)
	c.request(t, "GET", "/api/access", nil, 200, "")
	set := func(sql string) {
		t.Helper()
		if _, e := db.DB().Exec(sql); e != nil {
			t.Fatal(e)
		}
	}
	set("UPDATE admins SET role='viewer'")
	c.request(t, "GET", "/api/observer", nil, 403, "ACCESS_DENIED")
	set("UPDATE admins SET mfa=X'01'")
	for _, route := range []string{"/api/projects", "/api/host/studio-session", "/api/observer?view=audit", "/api/projects/" + id + "/servers", "/api/projects/" + id + "/audit", "/api/access"} {
		c.request(t, "GET", route, nil, 403, "ACCESS_DENIED")
	}
	c.request(t, "POST", "/api/projects/"+id+"/servers", map[string]string{"action": "scalingStatus"}, 403, "ACCESS_DENIED")
	set("UPDATE admins SET role='auditor'")
	c.request(t, "GET", "/api/observer?view=audit", nil, 403, "ACCESS_DENIED")
	set("INSERT INTO k3s_social_bindings VALUES('" + id + "',randomblob(32))")
	set("INSERT INTO manager_project_access SELECT id,'" + id + "','cluster','viewer' FROM admins")
	c.request(t, "GET", "/api/observer?view=audit&project="+id, nil, 403, "ACCESS_DENIED")
	set("UPDATE manager_project_access SET role='auditor'")
	c.request(t, "GET", "/api/observer?view=audit&project=other", nil, 403, "ACCESS_DENIED")
	c.request(t, "GET", "/api/observer?view=audit", nil, 200, "")
	c.request(t, "GET", "/api/projects/"+id+"/backups", nil, 403, "ACCESS_DENIED")
	set("UPDATE admins SET role='disabled'")
	c.request(t, "GET", "/api/observer?view=audit", nil, 401, "UNAUTHENTICATED")
}

func TestSignedHeartbeatDoesNotReplayOrMaskAnIncident(t *testing.T) {
	id := "ha.k3s-" + strings.Repeat("d", 32)
	key := []byte(strings.Repeat("s", 32))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	received := make(chan bool, 1)
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, key)
		mac.Write(data)
		var msg struct {
			Project string
			Event   auditEvent
		}
		ok := json.Unmarshal(data, &msg) == nil && msg.Project == id && msg.Event.Action == "manager.heartbeat" &&
			msg.Event.Outcome == "alive" && msg.Event.At >= time.Now().Unix()-5 && msg.Event.ID != "" &&
			r.Header.Get("Idempotency-Key") == msg.Event.ID &&
			hmac.Equal([]byte(r.Header.Get("X-SBI-Signature")), []byte("sha256="+hex.EncodeToString(mac.Sum(nil))))
		w.WriteHeader(503)
		received <- ok
	}))
	defer receiver.Close()
	m := monitor{RouterOptions{Auth: AuthOptions{k3sSocial: map[string]string{"id": id}}}, receiver.URL, key, receiver.Client()}
	done := make(chan struct{})
	go func() { defer close(done); m.heartbeat(ctx) }()
	select {
	case ok := <-received:
		if !ok {
			t.Fatal("heartbeat did not authenticate")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat timeout")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not stop")
	}
}
