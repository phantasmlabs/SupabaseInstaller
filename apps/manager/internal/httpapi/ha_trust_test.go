package httpapi

import (
	"strings"
	"testing"
)

func TestHATrustBoundary(t *testing.T) {
	checkFileEndpoints(t, "trust", "trust", "HA_TRUST_NOT_FOUND")
}
func TestHAWorkspaceBoundary(t *testing.T) {
	checkFileEndpoints(t, "workspace", "workspaces", "HA_WORKSPACE_NOT_FOUND")
}
func checkFileEndpoints(t *testing.T, action, listName, missing string) {
	t.Helper()
	const id = "0123456789abcdef0123456789abcdef"
	list := "/api/ha/" + listName
	target := list + "/" + id
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", list, nil, 401, "UNAUTHENTICATED")
	r := admin.request(t, "GET", list, nil, 200, "")
	if strings.TrimSpace(r.Body.String()) != `{"`+listName+`":[]}` || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unexpected node file inventory")
	}
	admin.request(t, "GET", list+"?x=1", nil, 400, "INVALID_HA_REQUEST")
	stale := admin
	stale.csrf = "invalid"
	for _, op := range []struct{ method, path string }{
		{"POST", "/api/ha/servers/" + id + "/" + action}, {"POST", target + "/verify"}, {"DELETE", target},
	} {
		stale.request(t, op.method, op.path, nil, 403, "INVALID_CSRF")
		admin.request(t, op.method, op.path+"?force=1", nil, 400, "INVALID_HA_REQUEST")
		admin.request(t, op.method, op.path, "{}", 400, "INVALID_HA_REQUEST")
		admin.request(t, op.method, strings.Replace(op.path, id, "bad", 1), nil, 400, "INVALID_HA_REQUEST")
		admin.request(t, op.method, op.path, nil, 404, missing)
	}
}

func TestHAPrimaryBoundary(t *testing.T) {
	checkFileEndpoints(t, "primary", "primaries", "HA_PRIMARY_NOT_FOUND")
}

func TestHAStandbyBoundary(t *testing.T) {
	checkFileEndpoints(t, "standbys/B", "standbys", "HA_STANDBY_NOT_FOUND")
	admin, _, _ := newNodeHTTPClient(t)
	const path = "/api/ha/servers/0123456789abcdef0123456789abcdef/standbys/"
	for _, seat := range []string{"A", "b", "D", "BC"} {
		admin.request(t, "POST", path+seat, nil, 400, "INVALID_HA_REQUEST")
	}
	admin.request(t, "POST", path+"C", nil, 404, "HA_STANDBY_NOT_FOUND")
}

func TestHAGatewayBoundary(t *testing.T) {
	checkFileEndpoints(t, "gateways/A", "gateways", "HA_GATEWAY_NOT_FOUND")
	admin, _, _ := newNodeHTTPClient(t)
	const path = "/api/ha/servers/0123456789abcdef0123456789abcdef/gateways/"
	admin.request(t, "POST", path+"a", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", path+"B", nil, 404, "HA_GATEWAY_NOT_FOUND")
}

func TestHAAppBoundary(t *testing.T) {
	checkFileEndpoints(t, "apps/A", "apps", "HA_APP_NOT_FOUND")
	admin, _, _ := newNodeHTTPClient(t)
	admin.request(t, "POST", "/api/ha/primaries/invalid/app-gateway", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", "/api/ha/primaries/0123456789abcdef0123456789abcdef/app-gateway", nil, 409, "HA_APP_CHANGED")
	admin.request(t, "GET", "/api/ha/servers/invalid/app-logs", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "GET", "/api/ha/servers/0123456789abcdef0123456789abcdef/app-logs", nil, 200, "")
	const batch = "/api/ha/servers/0123456789abcdef0123456789abcdef/app-batches/"
	for _, bad := range []string{"A", "AA", "BA", "ABD"} {
		admin.request(t, "POST", batch+bad, nil, 400, "INVALID_HA_REQUEST")
	}
	admin.request(t, "POST", batch+"AC", nil, 409, "HA_APP_BATCH_INCOMPLETE")
	const path = "/api/ha/servers/0123456789abcdef0123456789abcdef/apps/"
	for _, seat := range []string{"b", "D", "BC"} {
		admin.request(t, "POST", path+seat, nil, 400, "INVALID_HA_REQUEST")
	}
	for _, seat := range []string{"B", "C"} {
		admin.request(t, "POST", path+seat, nil, 404, "HA_APP_NOT_FOUND")
	}
}

func TestHAWriterBoundary(t *testing.T) {
	checkFileEndpoints(t, "writers/A", "writers", "HA_WRITER_NOT_FOUND")
	admin, _, _ := newNodeHTTPClient(t)
	const path = "/api/ha/servers/0123456789abcdef0123456789abcdef/writers/"
	for _, seat := range []string{"b", "D", "BC"} {
		admin.request(t, "POST", path+seat, nil, 400, "INVALID_HA_REQUEST")
	}
	for _, seat := range []string{"B", "C"} {
		admin.request(t, "POST", path+seat, nil, 404, "HA_WRITER_NOT_FOUND")
	}
}

func TestGatewayRoutesBoundary(t *testing.T) {
	const path = "/api/ha/primaries/0123456789abcdef0123456789abcdef/gateway-routes"
	admin, _, _ := newNodeHTTPClient(t)
	bad := admin
	bad.csrf = "old"
	bad.request(t, "POST", path, nil, 403, "INVALID_CSRF")
	admin.request(t, "POST", path, "{}", 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", "/api/ha/primaries/bad/gateway-routes", nil, 400, "INVALID_HA_REQUEST")
	response := admin.request(t, "POST", path, nil, 409, "HA_GATEWAY_CHANGED")
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("gateway report should not be cached")
	}
}
