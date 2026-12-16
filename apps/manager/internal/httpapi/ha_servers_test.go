package httpapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHAServerBoundary(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	const list = "/api/ha/servers"
	const target = list + "/" + id
	const prepare = "/api/ha/allocations/" + id + "/server"
	const slug = `{"slug":"example-1"}`
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", list, nil, 401, "UNAUTHENTICATED")
	res := admin.request(t, "GET", list, nil, 200, "")
	var empty struct {
		Servers         []any
		Shutdowns       map[string]string
		RuntimeCleanups map[string]string
		MaintenanceRuns map[string]string
	}
	if res.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(res.Body.Bytes(), &empty) != nil || empty.Servers == nil || len(empty.Servers) != 0 || empty.RuntimeCleanups == nil || empty.MaintenanceRuns == nil || empty.Shutdowns == nil || len(empty.Shutdowns) != 0 {
		t.Fatal("expected empty non-cacheable server inventory")
	}
	admin.request(t, "GET", list+"?state=all", nil, 400, "INVALID_HA_REQUEST")
	bad := admin
	bad.csrf = "stale"
	for _, op := range []struct{ method, path, body string }{
		{"POST", prepare, slug}, {"POST", target + "/verify", ""}, {"DELETE", target, ""},
	} {
		bad.request(t, op.method, op.path, op.body, 403, "INVALID_CSRF")
		admin.request(t, op.method, strings.Replace(op.path, id, "unknown", 1), op.body, 400, "INVALID_HA_REQUEST")
		admin.request(t, op.method, op.path+"?force=true", op.body, 400, "INVALID_HA_REQUEST")
		admin.request(t, op.method, op.path, "{}", 400, "INVALID_HA_REQUEST")
		admin.request(t, op.method, op.path, op.body, 404, "HA_SERVER_NOT_FOUND")
	}
	for _, raw := range []string{
		"", `null`, `{"Slug":"example"}`, `{"slug":"x","slug":"x"}`, `{"slug":"x","\u0073lug":"y"}`,
		`{"slug":"x","generation":1}`, `{"slug":"x","state":"running"}`, `{"slug":"x"}{}`,
		`{"slug":"-x"}`, `{"slug":"x.y"}`, `{"slug":"X"}`, `{"slug":null}`, strings.Repeat(" ", 1024) + slug,
	} {
		admin.request(t, "POST", prepare, raw, 400, "INVALID_HA_REQUEST")
	}
}

func TestHAMaintenanceBoundary(t *testing.T) {
	admin, _, _ := newNodeHTTPClient(t)
	const base = "/api/ha/servers/0123456789abcdef0123456789abcdef/maintenance/"
	const path = base + "abcdef0123456789abcdef0123456789"
	bad := admin
	bad.csrf = "stale"
	const purge = path + "/data/1234567890abcdef1234567890abcdef"
	const confirmation = `{"confirm":"DELETE 0123456789abcdef0123456789abcdef"}`
	bad.request(t, "DELETE", purge, confirmation, 403, "INVALID_CSRF")
	for _, raw := range []string{"{}", `{"confirm":"DELETE other"}`, `{"confirm":"DELETE 0123456789abcdef0123456789abcdef","force":true}`} {
		admin.request(t, "DELETE", purge, raw, 400, "INVALID_HA_REQUEST")
	}
	admin.request(t, "DELETE", purge, confirmation, 409, "HA_DATA_PURGE_CONFLICT")
	const cleanup = path + "/runtime/1234567890abcdef1234567890abcdef"
	bad.request(t, "DELETE", cleanup, nil, 403, "INVALID_CSRF")
	admin.request(t, "DELETE", path+"/runtime/bad", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "DELETE", cleanup, "{}", 400, "INVALID_HA_REQUEST")
	admin.request(t, "DELETE", cleanup+"?force=1", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "DELETE", cleanup, nil, 409, "HA_MAINTENANCE_CONFLICT")
	const shutdown = path + "/shutdown/1234567890abcdef1234567890abcdef"
	bad.request(t, "POST", shutdown, nil, 403, "INVALID_CSRF")
	admin.request(t, "POST", path+"/shutdown/bad", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", shutdown, "{}", 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", shutdown+"?force=1", nil, 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", shutdown, nil, 409, "HA_MAINTENANCE_CONFLICT")
	for _, method := range []string{"POST", "DELETE"} {
		bad.request(t, method, path, nil, 403, "INVALID_CSRF")
		admin.request(t, method, base+"bad", nil, 400, "INVALID_HA_REQUEST")
		admin.request(t, method, path, "{}", 400, "INVALID_HA_REQUEST")
		admin.request(t, method, path, nil, 409, "HA_MAINTENANCE_CONFLICT")
	}
}
