package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/internal/contracts"
)

func TestHAPreflightIsClusterOnly(t *testing.T) {
	database := deploymentDatabase(t)
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	client := authenticatedHTTPClient(t, NewRouter(RouterOptions{Auth: AuthOptions{Service: auth.NewService(database, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin}}))
	for _, method := range []string{"GET", "POST"} {
		client.request(t, method, "/api/ha/preflight", "{}", 404, "")
	}
	client.request(t, "GET", "/api/ha/stages", nil, 404, "")
	client.request(t, "GET", "/api/ha/allocations", nil, 404, "")
	client.request(t, "GET", "/api/ha/servers", nil, 404, "")
	client.request(t, "POST", "/api/ha/allocations/id/server", nil, 404, "")
	client.request(t, "POST", "/api/ha/servers/id/verify", nil, 404, "")
	client.request(t, "DELETE", "/api/ha/servers/id", nil, 404, "")
	client.request(t, "POST", "/api/ha/stages/id/allocate", nil, 404, "")
	client.request(t, "POST", "/api/ha/allocations/id/verify", nil, 404, "")
	client.request(t, "DELETE", "/api/ha/allocations/id", nil, 404, "")
	client.request(t, "POST", "/api/ha/reservations/id/stage", nil, 404, "")
	client.request(t, "DELETE", "/api/ha/stages/id", nil, 404, "")
	client.request(t, "POST", "/api/ha/stages/id/verify", nil, 404, "")
	if strings.Contains(client.request(t, "GET", "/api/session", nil, 200, "").Body.String(), "haPreflight") {
		t.Fatal("standalone session advertised HA")
	}
}

func TestHAPreflightStrictAdminReadOnly(t *testing.T) {
	const path = "/api/ha/preflight"
	client, db, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: client.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	anon.request(t, "POST", path, "{}", 403, "INVALID_CSRF")
	foreign := client
	foreign.origin = "https://example.invalid"
	foreign.request(t, "POST", path, "{}", 403, "INVALID_ORIGIN")
	stale := client
	stale.csrf = "bad"
	stale.request(t, "POST", path, "{}", 403, "INVALID_CSRF")
	invite := nodes.Registration{ID: "node-a", Address: nodeTestAddress, FailureDomain: "site-a", Fingerprint: strings.Repeat("d", 64)}
	client.request(t, "POST", nodeInvitations, invite, 201, "")
	res := client.request(t, "GET", path, nil, 200, "")
	var inv contracts.HAInventory
	if json.Unmarshal(res.Body.Bytes(), &inv) != nil || len(inv.Nodes) != 1 || inv.Nodes[0].ID != "node-a" || inv.Example.Mode != "ha" || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing cluster inventory")
	}
	for _, secret := range []string{nodeTestAddress, invite.Fingerprint, "credential", "fingerprint", "token"} {
		if strings.Contains(res.Body.String(), secret) {
			t.Fatal("inventory leaked enrollment details")
		}
	}
	p := inv.Example
	p.Members[0].NodeID, p.Members[0].Generation = "node-a", 1
	checked := client.request(t, "POST", path, p, 200, "")
	var report contracts.HAPreflightReport
	if json.Unmarshal(checked.Body.Bytes(), &report) != nil || report.DeploymentAllowed || len(report.ReleaseBlockers) == 0 || len(report.Issues) == 0 || len(report.Members) != 1 || report.Members[0].Usable || checked.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unsafe or incomplete preflight response")
	}
	data, _ := json.Marshal(p)
	text := string(data)
	for _, bad := range []string{
		text + " {}", text + strings.Repeat(" ", 32<<10), strings.Replace(text, `"generation":1`, `"generation":1,"generation":1`, 1),
		strings.Replace(text, `"generation":1`, `"Generation":1`, 1), strings.Replace(text, `"replicas":[1,1,1]`, `"replicas":[1,1,1,0]`, 1),
		strings.Replace(text, `"requireZeroLoss":false`, `"requireZeroLoss":null`, 1), strings.Replace(text, `"requireZeroLoss":false,`, "", 1),
		strings.Replace(text, `"mode":"ha"`, `"mode":"ha","deploy":true`, 1),
	} {
		client.request(t, "POST", path, bad, 400, "INVALID_HA_REQUEST")
	}
	client.request(t, "POST", path+"?create=true", p, 400, "INVALID_HA_REQUEST")
	p.Mode = "standalone"
	client.request(t, "POST", path, p, 422, "INVALID_HA_PLAN")
	draft := projectDraftFixture()
	draft.Deployment.Mode = "ha"
	client.request(t, "POST", "/api/projects", draft, 422, "DEPLOYMENT_UNAVAILABLE")
	if projects, err := db.ListProjects(t.Context()); err != nil || len(projects) != 0 {
		t.Fatal("planning or HA creation mutated projects")
	}
	if !strings.Contains(client.request(t, "GET", "/api/session", nil, 200, "").Body.String(), `"haPreflight":true`) {
		t.Fatal("missing cluster feature marker")
	}
}

func TestHAReservationBoundary(t *testing.T) {
	const path = "/api/ha/reservations"
	const target = path + "/0123456789abcdef0123456789abcdef"
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	bad := admin
	bad.csrf = "invalid"
	const stages = "/api/ha/stages"
	const attempt = stages + "/0123456789abcdef0123456789abcdef"
	anon.request(t, "GET", stages, nil, 401, "UNAUTHENTICATED")
	rows := admin.request(t, "GET", stages, nil, 200, "")
	if strings.TrimSpace(rows.Body.String()) != `{"stages":[]}` || rows.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("invalid empty stage list")
	}
	for method, endpoint := range map[string]string{"POST": target + "/stage", "DELETE": attempt} {
		bad.request(t, method, endpoint, nil, 403, "INVALID_CSRF")
		admin.request(t, method, endpoint, "{}", 400, "INVALID_HA_REQUEST")
		admin.request(t, method, endpoint+"?start=true", nil, 400, "INVALID_HA_REQUEST")
	}
	admin.request(t, "POST", target+"/stage", nil, 404, "HA_RESERVATION_NOT_FOUND")
	admin.request(t, "DELETE", attempt, nil, 404, "HA_STAGE_NOT_FOUND")
	admin.request(t, "DELETE", stages+"/invalid", nil, 400, "INVALID_HA_REQUEST")
	bad.request(t, "POST", attempt+"/verify", nil, 403, "INVALID_CSRF")
	admin.request(t, "POST", attempt+"/verify", "{}", 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", attempt+"/verify?deploy=true", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", attempt+"/verify", nil, 404, "HA_STAGE_NOT_FOUND")
	for method, endpoint := range map[string]string{"DELETE": target, "POST": target + "/verify"} {
		bad.request(t, method, endpoint, nil, 403, "INVALID_CSRF")
		admin.request(t, method, endpoint, "{}", 400, "INVALID_HA_REQUEST")
		admin.request(t, method, endpoint+"?start=true", nil, 400, "INVALID_HA_REQUEST")
		admin.request(t, method, endpoint, nil, 404, "HA_RESERVATION_NOT_FOUND")
	}
	admin.request(t, "POST", path, "{}", 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", path+"/unknown/verify", nil, 400, "INVALID_HA_REQUEST")
	endpoint := admin.request(t, "GET", path, nil, 200, "")
	if strings.TrimSpace(endpoint.Body.String()) != `{"reservations":[]}` || endpoint.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("invalid empty reservation list")
	}
	standalone := nodeHTTPClient{handler: NewRouter(RouterOptions{})}
	standalone.request(t, "GET", path, nil, 404, "")
	standalone.request(t, "POST", target+"/verify", nil, 404, "")
}
