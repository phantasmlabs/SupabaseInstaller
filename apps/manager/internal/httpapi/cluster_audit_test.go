package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
)

func TestClusterAuditAuthorizationAndAlerts(t *testing.T) {
	client, db, _ := newNodeHTTPClient(t)
	id := "ha.k3s-" + strings.Repeat("a", 32)
	base := "/api/projects/" + id
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	service := auth.NewService(db, hasher, rand.Reader, time.Now)
	opts := RouterOptions{ClusterAudit: db, ProjectServersSocket: "/not-installed.sock", Auth: AuthOptions{Service: service,
		PublicOrigin: nodeTestOrigin, k3sSocial: map[string]string{"cluster": "cluster", "name": "shop", "namespace": "lab", "id": id}}}
	client.handler = NewRouter(opts)
	token := strings.Repeat("b", 64)
	const password = "correct horse battery staple"
	request := map[string]string{"action": "lifecycleApply", "operation": "delete", "approval": token, "confirmation": "shop", "adminPassword": "wrong-secret"}
	client.request(t, "POST", base+"/servers", request, 403, "RECENT_AUTH_REQUIRED")
	request["adminPassword"] = password
	client.request(t, "POST", base+"/servers", request, 503, "JOIN_OFFLINE")
	opts.ClusterReadOnly = true
	client.handler = NewRouter(opts)
	client.request(t, "POST", base+"/servers", request, 403, "READ_ONLY")
	opts.ClusterReadOnly = false
	client.handler = NewRouter(opts)
	other, err := service.Login(t.Context(), "admin", password)
	if err != nil {
		t.Fatal(err)
	}
	client.request(t, "POST", base+"/revoke-other-sessions", map[string]string{"password": password}, 204, "")
	if _, err = service.Authenticate(t.Context(), other.Token); err == nil {
		t.Fatal("other session still active")
	}
	ctx := context.WithValue(t.Context(), eventKey{}, &observation{db: db, project: id})
	now := time.Now()
	codes := backupAlerts([]clusterJob{{Status: "FAILED"}}, nil, now)
	if err = alarms(ctx, "recovery", now.Unix(), codes); err != nil {
		t.Fatal(err)
	}
	health := clusterHealth{At: now.Unix(), Operations: &liveOperations{Disk: 40, Usable: 97, Workloads: []liveDeployment{{Desired: 1}}}}
	for i := 0; i < 2; i++ {
		if err = alarms(ctx, "health", health.At, health.alarms(health.At)); err != nil {
			t.Fatal(err)
		}
	}
	if err = alarms(ctx, "health", health.At+1, nil); err != nil {
		t.Fatal(err)
	}
	result := client.request(t, "GET", base+"/audit?download=1", nil, 200, "")
	body := result.Body.String()
	for _, bad := range []string{token, "wrong-secret", password, "privateKey", "approval"} {
		if strings.Contains(body, bad) {
			t.Fatal("sensitive audit field")
		}
	}
	var events []auditEvent
	if json.Unmarshal(result.Body.Bytes(), &events) != nil || len(events) != 7 || events[0].Outcome != "cleared" || !strings.Contains(body, "backup, expired") || !strings.Contains(body, "replicas") || !strings.Contains(body, "unconfirmed") {
		t.Fatal("audit or incident history incomplete")
	}
	for _, e := range events {
		if len(e.ID) != 32 || e.Actor == "" {
			t.Fatal("missing event identity")
		}
	}
}

func TestClusterMetricAllowlist(t *testing.T) {
	body := `{"action":"scalingPlan","enabled":true,"minReplicas":1,"maxReplicas":2,"cpuPercent":60,"budgetCents":0,"maxWorkers":0,"restRps":20,"functionsActive":2}`
	if !readJoinRequest(strings.NewReader(body), &joinRequest{}) {
		t.Fatal("business targets rejected")
	}
	for _, bad := range []string{strings.Replace(body, "20", "0", 1), strings.Replace(body, "restRps", "query", 1), strings.Replace(body, "20", "null", 1)} {
		if readJoinRequest(strings.NewReader(bad), &joinRequest{}) {
			t.Fatal("malformed metric accepted")
		}
	}
}

func TestIdleMeterCannotClearErrorAlarm(t *testing.T) {
	db := deploymentDatabase(t)
	ctx := context.WithValue(t.Context(), eventKey{}, &observation{db: db, project: "shop", notify: true})
	h := clusterHealth{At: time.Now().Unix(), Alerts: []string{"errors"}, Operations: &liveOperations{Signals: map[string]float64{"gatewayErrors": 2}}}
	if err := recordHealth(ctx, &h); err != nil {
		t.Fatal(err)
	}
	h.Alerts = nil
	h.Operations.Signals = nil
	if err := recordHealth(ctx, &h); err != nil {
		t.Fatal(err)
	}
	var n int
	if db.DB().QueryRow("SELECT count(*) FROM alert_outbox").Scan(&n) != nil || n != 1 {
		t.Fatal("idle window fired a recovery")
	}
	h.Operations.Signals = map[string]float64{"gatewayErrors": 0}
	if err := recordHealth(ctx, &h); err != nil {
		t.Fatal(err)
	}
	if db.DB().QueryRow("SELECT count(*) FROM alert_outbox").Scan(&n) != nil || n != 2 {
		t.Fatal("missing recovery")
	}
}
