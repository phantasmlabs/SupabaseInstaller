package httpapi

import (
	"strings"
	"testing"
)

func TestHAAllocationBoundary(t *testing.T) {
	const path = "/api/ha/allocations"
	const id = "0123456789abcdef0123456789abcdef"
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	res := admin.request(t, "GET", path, nil, 200, "")
	if res.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(res.Body.String()) != `{"allocations":[]}` {
		t.Fatal("missing allocation list")
	}
	admin.request(t, "GET", path+"?id="+id, nil, 400, "INVALID_HA_REQUEST")
	bad := admin
	bad.csrf = "stale"
	for _, target := range []struct{ method, path string }{
		{"POST", "/api/ha/stages/" + id + "/allocate"},
		{"POST", path + "/" + id + "/verify"},
		{"DELETE", path + "/" + id},
	} {
		method, url := target.method, target.path
		bad.request(t, method, url, nil, 403, "INVALID_CSRF")
		admin.request(t, method, url, "{}", 400, "INVALID_HA_REQUEST")
		admin.request(t, method, url+"?bypass=true", nil, 400, "INVALID_HA_REQUEST")
		admin.request(t, method, strings.Replace(url, id, "unknown", 1), nil, 400, "INVALID_HA_REQUEST")
		admin.request(t, method, url, nil, 404, "HA_ALLOCATION_NOT_FOUND")
	}
}
