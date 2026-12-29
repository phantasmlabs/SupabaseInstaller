package httpapi

import "testing"

func TestHACreationBoundary(t *testing.T) {
	const path = "/api/ha/allocations/0123456789abcdef0123456789abcdef/create"
	const valid = `{"slug":"bee","confirm":"CREATE bee"}`
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	anon.request(t, "POST", path, valid, 403, "INVALID_CSRF")
	bad := admin
	bad.csrf = "stale"
	bad.request(t, "POST", path, valid, 403, "INVALID_CSRF")
	for _, body := range []string{`{}`, `{"slug":"bee"}`, `{"slug":"Bee","confirm":"CREATE Bee"}`, `{"slug":"bee","confirm":"CREATE bee","public":true}`, `{"slug":"bee","confirm":"CREATE another"}`, `{"slug":"bee","slug":"bee","confirm":"CREATE bee"}`} {
		admin.request(t, "POST", path, body, 400, "INVALID_HA_REQUEST")
	}
	admin.request(t, "POST", path+"?force=true", valid, 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", path, valid, 404, "HA_ALLOCATION_NOT_FOUND")
}
