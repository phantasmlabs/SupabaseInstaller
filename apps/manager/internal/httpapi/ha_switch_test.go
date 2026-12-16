package httpapi

import (
	"strings"
	"testing"
)

func TestHASwitchAdmission(t *testing.T) {
	c, _, _ := newNodeHTTPClient(t)
	path := "/api/ha/primaries/" + strings.Repeat("a", 32)
	anon := nodeHTTPClient{handler: c.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", "/api/ha/switches", nil, 401, "UNAUTHENTICATED")
	got := c.request(t, "GET", "/api/ha/switches", nil, 200, "")
	if strings.TrimSpace(got.Body.String()) != `{"switches":[]}` || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unsafe switch listing")
	}
	stale := c
	stale.csrf = "bad"
	for _, suffix := range []string{"/writer-routes", "/writer", "/switch/B", "/switch/verify"} {
		stale.request(t, "POST", path+suffix, nil, 403, "INVALID_CSRF")
		c.request(t, "POST", path+suffix, "{}", 400, "INVALID_HA_REQUEST")
		c.request(t, "POST", path+suffix+"?force=1", nil, 400, "INVALID_HA_REQUEST")
	}
	c.request(t, "POST", path+"/switch/b", nil, 400, "INVALID_HA_REQUEST")
	c.request(t, "POST", path+"/switch/B", nil, 404, "HA_SWITCH_NOT_FOUND")
	c.request(t, "POST", path+"/writer", nil, 404, "HA_SWITCH_NOT_FOUND")
	c.request(t, "POST", path+"/switch/verify", nil, 409, "HA_SWITCH_CONFLICT")
}
