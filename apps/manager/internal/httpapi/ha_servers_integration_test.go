//go:build integration

package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"testing"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

const serverList = "/api/ha/servers"

// Keep the credentials inside the Go fixture. Neither the HTTP client nor
// the Docker control pipe is a key distribution channel.
func checkServerKeyRestart(t *testing.T, admin *nodeHTTPClient, db *store.Store, cipher *secrets.Cipher, path string, server contracts.HAServer, raw []byte, reopen func(*secrets.Cipher) *store.Store) {
	t.Helper()
	ctx := t.Context()
	saved, err := db.HAServerEnvelope(ctx, server)
	if err != nil {
		t.Fatal("missing prepared credentials")
	}
	keys, err := cipher.OpenHAServerEnvelope(server, saved)
	if err != nil {
		t.Fatal("cannot authenticate initial credentials")
	}
	data, err := json.Marshal(keys)
	var fields map[string]string
	if err != nil || json.Unmarshal(data, &fields) != nil || len(fields) < 13 {
		t.Fatal("incomplete credentials")
	}
	bodies := [][]byte{raw, admin.request(t, "GET", serverList, nil, 200, "").Body.Bytes()}
	for _, b := range bodies {
		if bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString(saved.Nonce))) ||
			bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString(saved.Ciphertext))) {
			t.Fatal("secret envelope exposed by HTTP")
		}
	}
	for _, suffix := range []string{"", "-wal", "-journal"} {
		b, err := os.ReadFile(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal("could not inspect fixture database")
		}
		bodies = append(bodies, b)
	}
	for _, b := range bodies {
		for _, key := range fields {
			if key == "" || bytes.Contains(b, []byte(key)) {
				t.Fatal("empty key or exposed credential")
			}
		}
	}
	wrong, err := secrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	reopen(wrong)
	admin.request(t, "POST", serverList+"/"+server.ID+"/verify", nil, 503, "HA_SERVER_KEYS_UNAVAILABLE")
	admin.request(t, "POST", "/api/ha/allocations/"+server.ID+"/server", map[string]string{"slug": server.Slug}, 503, "HA_SERVER_KEYS_UNAVAILABLE")
	recovered, err := reopen(cipher).HAServerEnvelope(ctx, server)
	if err != nil || !reflect.DeepEqual(saved, recovered) {
		t.Fatal("server key envelope changed after reopen")
	}
	restored, err := cipher.OpenHAServerEnvelope(server, recovered)
	if err != nil || restored != keys {
		t.Fatal("project keys changed on restart")
	}
}

func fixtureServers(t *testing.T, admin *nodeHTTPClient) []contracts.HAServer {
	t.Helper()
	return bootstrapReply[struct{ Servers []contracts.HAServer }](t, admin.request(t, "GET", serverList, nil, 200, "")).Servers
}

func checkBootstrapServer(t *testing.T, admin *nodeHTTPClient, faults *stageFaults, a contracts.HAAllocation, restart func(contracts.HAServer, []byte)) contracts.HAServer {
	t.Helper()
	allocation := "/api/ha/allocations/" + a.ID
	prepare := allocation + "/server"
	verify := serverList + "/" + a.ID + "/verify"
	body := map[string]string{"slug": "bee"}
	// Block one mTLS build probe. Old evidence alone cannot grant ownership.
	faults.blockBuild.Store(true)
	failed := admin.request(t, "POST", prepare, body, 409, "HA_ALLOCATION_CHANGED")
	if bytes.Contains(failed.Body.Bytes(), []byte("private-agent-detail")) || len(fixtureServers(t, admin)) != 0 {
		t.Fatal("failed preparation exposed peer details or retained a manifest")
	}
	faults.blockBuild.Store(false)
	response := admin.request(t, "POST", prepare, body, 201, "")
	original := bootstrapReply[contracts.HAServer](t, response)
	if original.State != "prepared" || original.Slug != "bee" || original.ID != a.ID || habootstrap.ValidateServer(original, a) != nil {
		t.Fatal("unexpected server manifest")
	}
	for _, key := range []string{"password", "10.1.1.1", "fingerprint", "PRIVATE KEY", "agentSha256"} {
		if bytes.Contains(response.Body.Bytes(), []byte(key)) {
			t.Fatal("private data in server manifest")
		}
	}
	// A retry after losing the response must return that exact identity.
	restart(original, response.Body.Bytes())
	faults.blockBuild.Store(true)
	retry := bootstrapReply[contracts.HAServer](t, admin.request(t, "POST", prepare, body, 200, ""))
	stored := fixtureServers(t, admin)
	if len(stored) != 1 || !reflect.DeepEqual(stored[0], original) || !reflect.DeepEqual(retry, original) {
		t.Fatal("server identity changed after reopen")
	}
	admin.request(t, "POST", verify, nil, 409, "HA_ALLOCATION_CHANGED")
	admin.request(t, "POST", prepare, map[string]string{"slug": "other"}, 409, "HA_SERVER_CONFLICT")
	admin.request(t, "DELETE", allocation, nil, 409, "HA_ALLOCATION_CONFLICT")
	faults.blockBuild.Store(false)
	// Neither lifecycle nor uniqueness checks may mistake this for an
	// ordinary project. Check slug and domain separately.
	admin.request(t, "GET", "/api/projects/"+original.ID, nil, 404, "PROJECT_NOT_FOUND")
	admin.request(t, "POST", "/api/projects/"+original.ID+"/start", nil, 404, "PROJECT_NOT_FOUND")
	admin.request(t, "DELETE", "/api/projects/"+original.ID, map[string]string{"mode": "data", "confirmation": original.Slug}, 404, "PROJECT_NOT_FOUND")
	draft := projectDraftFixture()
	admin.request(t, "POST", "/api/projects", draft, 409, "PROJECT_CONFLICT")
	draft.Slug = "api"
	draft.Configuration.General.Domain = "api.example.test"
	draft.Configuration.General.SiteURL = "https://example.test"
	admin.request(t, "POST", "/api/projects", draft, 409, "PROJECT_CONFLICT")
	current := bootstrapReply[contracts.HAServer](t, admin.request(t, "POST", verify, nil, 200, ""))
	if !reflect.DeepEqual(current, original) {
		t.Fatal("server changed on recheck")
	}
	return current
}

func retireBootstrapServer(t *testing.T, admin *nodeHTTPClient, reopen func() http.Handler, s contracts.HAServer) {
	t.Helper()
	target := serverList + "/" + s.ID
	admin.request(t, "DELETE", target, nil, 204, "")
	admin.handler = reopen()
	admin.request(t, "DELETE", target, nil, 204, "")
	admin.request(t, "POST", target+"/verify", nil, 404, "HA_SERVER_NOT_FOUND")
	admin.request(t, "POST", "/api/ha/allocations/"+s.ID+"/server", map[string]string{"slug": s.Slug}, 409, "HA_SERVER_CONFLICT")
	retired := fixtureServers(t, admin)
	s.State = "retired"
	if len(retired) != 1 || !reflect.DeepEqual(retired[0], s) {
		t.Fatal("lost retired identity")
	}
	admin.request(t, "POST", "/api/projects", projectDraftFixture(), 409, "PROJECT_CONFLICT")
}
