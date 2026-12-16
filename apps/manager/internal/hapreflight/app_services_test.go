package hapreflight

import (
	"supabase-manager/internal/contracts"
	"testing"
)

func TestServiceSelection(t *testing.T) {
	var a contracts.HAApp
	plan := map[string]int{"auth": 2, "storage": 1, "supavisor": 3}
	t.Setenv("HA_APP_SERVICES", "")
	if selectAppServices(&a, plan) != nil || a != (contracts.HAApp{}) {
		t.Fatal("legacy apps changed")
	}
	t.Setenv("HA_APP_SERVICES", "auth,storage,supavisor")
	t.Setenv("HA_STORAGE_S3_ENDPOINT", "")
	if selectAppServices(&a, plan) == nil {
		t.Fatal("missing shared storage accepted")
	}
	t.Setenv("HA_STORAGE_S3_ENDPOINT", "https://objects.internal")
	t.Setenv("HA_STORAGE_S3_BUCKET", "test-bucket")
	t.Setenv("HA_STORAGE_S3_REGION", "us-east-1")
	if selectAppServices(&a, plan) != nil || a.Auth != 2 || a.Storage != 1 || a.Supavisor != 3 || len(a.StorageBackendSHA256) != 64 {
		t.Fatal("services did not match plan")
	}
	a.Storage++
	if a.MatchesServices(plan) {
		t.Fatal("drift accepted")
	}
}

func TestEnabledAppPlacement(t *testing.T) {
	t.Setenv("HA_APP_SERVICES", "auth,supavisor")
	e := evaluation{plan: Example(8000)}
	e.appPolicies()
	if len(e.report.Issues) != 0 {
		t.Fatal(e.report.Issues)
	}
	for i, s := range e.plan.Services {
		switch s.Name {
		case "functions":
			e.plan.Services[i].Replicas[1] = 0
		case "auth":
			e.plan.Services[i].Path = "pooler"
		}
	}
	e.appPolicies()
	if len(e.report.Issues) != 3 || e.report.Issues[0].Code != "app_connection" || e.report.Issues[1].Code != "app_placement" {
		t.Fatal(e.report.Issues)
	}
	for _, cfg := range []string{"auth,auth", "unknown", "storage"} {
		t.Setenv("HA_APP_SERVICES", cfg)
		t.Setenv("HA_STORAGE_S3_ENDPOINT", "")
		e.report.Issues = nil
		e.appPolicies()
		if len(e.report.Issues) != 1 || e.report.Issues[0].Code != "app_settings" {
			t.Fatal(cfg, e.report.Issues)
		}
	}
}

func TestBatchRejectsMixedServices(t *testing.T) {
	t.Setenv("HA_APP_SERVICES", "auth")
	server := contracts.HAServer{ID: "server"}
	server.Members[1] = contracts.HAServerMember{Seat: "B", NodeID: "node-b", Replicas: map[string]int{"auth": 2}}
	rows := []contracts.HAApp{{ServerID: "other"}, {ServerID: server.ID, State: "running", Seat: "B", NodeID: "node-b", Auth: 2}}
	if checkBatchServices(server, rows) != nil {
		t.Fatal("matching profile blocked")
	}
	rows[1].Auth = 0
	if checkBatchServices(server, rows) != ErrAppChanged {
		t.Fatal("accepted legacy seat")
	}
}

func TestManualLinkingDeployment(t *testing.T) {
	t.Setenv("HA_APP_SERVICES", "auth")
	t.Setenv("HA_SOCIAL_SERVER_ID", "bee")
	t.Setenv("HA_SOCIAL_API_ORIGIN", "https://api.example.test")
	t.Setenv("HA_SOCIAL_SITE_ORIGIN", "https://app.example.test")
	t.Setenv("HA_SOCIAL_LOGIN_IP", "")
	for _, value := range []string{"", "false", "true", "on"} {
		t.Setenv("HA_SOCIAL_MANUAL_LINKING", value)
		a := contracts.HAApp{ServerID: "bee"}
		err := selectAppServices(&a, map[string]int{"auth": 2})
		if (err != nil) != (value == "on") || a.AuthManualLinking != (value == "true") {
			t.Fatalf("manual linking %q: %v", value, err)
		}
	}
}
