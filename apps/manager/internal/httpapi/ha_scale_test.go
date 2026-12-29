package httpapi

import "testing"

func TestHAScaleBoundary(t *testing.T) {
	const path = "/api/ha/servers/0123456789abcdef0123456789abcdef/scale-batch"
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	bad := admin
	bad.csrf = "expired"
	bad.request(t, "POST", path, "{}", 403, "INVALID_CSRF")
	admin.request(t, "GET", path+"?force=true", nil, 400, "HA_SCALE_INVALID")
	for _, body := range []string{`{}`, `{"edgeCount":2,"edgeCount":1}`, `{"force":true}`, `{"edgeCount":1,"seats":[{"seat":"A","rest":1,"functions":1}]}`} {
		admin.request(t, "POST", path, body, 400, "HA_SCALE_INVALID")
	}
}
