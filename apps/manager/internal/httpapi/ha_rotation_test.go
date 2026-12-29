package httpapi

import "testing"

func TestRotationAndReleaseBoundary(t *testing.T) {
	c, _, _ := newNodeHTTPClient(t)
	const id = "0123456789abcdef0123456789abcdef"
	const root = "/api/ha/trust-rotations"
	c.request(t, "GET", root, nil, 200, "")
	c.request(t, "POST", root+"/bad", nil, 400, "INVALID_HA_REQUEST")
	c.request(t, "DELETE", root+"/"+id+"/"+id, nil, 400, "INVALID_HA_REQUEST")
	c.request(t, "POST", root+"/"+id+"/verify", "{}", 400, "INVALID_HA_REQUEST")
	const path = "/api/ha/servers/" + id + "/functions"
	c.request(t, "GET", path+"/seats", nil, 200, "")
	c.request(t, "POST", path+"/rollout", `{"name":"demo","sha256":"","expected":""}`, 400, "HA_FUNCTION_INVALID")
	const pg = root + "/" + id + "/1123456789abcdef0123456789abcdef/postgres/"
	c.request(t, "POST", pg+"2/preview", nil, 400, "INVALID_HA_REQUEST")
	c.request(t, "POST", pg+"3/preview", "{}", 400, "INVALID_HA_REQUEST")
	c.request(t, "POST", pg+"3/apply/bad", nil, 400, "INVALID_HA_REQUEST")
	c.request(t, "POST", pg+"3/preview", nil, 404, "HA_ROTATION_NOT_FOUND")
	c.csrf = "invalid"
	for _, p := range []string{root + "/" + id, path + "/rollout", pg + "3/preview", pg + "3/apply/" + id + id} {
		c.request(t, "POST", p, nil, 403, "INVALID_CSRF")
	}
}
