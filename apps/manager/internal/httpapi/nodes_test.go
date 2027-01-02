package httpapi

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

const (
	nodeTestOrigin  = "https://manager.example.com"
	nodeTestAddress = "10.1.2.3:9443"
	nodeInvitations = "/api/nodes/invitations"
)

type nodeHTTPClient struct {
	handler http.Handler
	cookie  *http.Cookie
	origin  string
	csrf    string
}

func (c nodeHTTPClient) request(t *testing.T, method, path string, body any, status int, code string) *httptest.ResponseRecorder {
	t.Helper()
	var data []byte
	if raw, ok := body.(string); ok {
		data = []byte(raw)
	} else if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, nodeTestOrigin+path, bytes.NewReader(data))
	r.Header.Set("Content-Type", "application/json")
	if c.origin != "" {
		r.Header.Set("Origin", c.origin)
	}
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	if c.csrf != "" {
		r.Header.Set("X-CSRF-Token", c.csrf)
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, r)
	// Never log response bodies here. They may contain credentials.
	if w.Code != status {
		var result struct{ Error struct{ Code string } }
		_ = json.Unmarshal(w.Body.Bytes(), &result)
		t.Fatalf("%s %s returned %d (%s), want %d", method, path, w.Code, result.Error.Code, status)
	}
	if code != "" {
		var result struct{ Error struct{ Code string } }
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Error.Code != code {
			t.Fatalf("%s %s error code = %q, want %q", method, path, result.Error.Code, code)
		}
	}
	return w
}

func newNodeHTTPClient(t *testing.T) (nodeHTTPClient, *store.Store, *secrets.Cipher) {
	t.Helper()
	db := deploymentDatabase(t)
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	handler := NewRouter(RouterOptions{
		Auth:          AuthOptions{Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin, SecureCookies: true},
		Nodes:         nodes.New(db, cipher, 8000, 8999),
		HostResources: hostResourcesProviderStub{},
		Projects:      ProjectOptions{Projects: project.NewService(db, func() string { return "standalone-project" }, time.Now), Installer: &fakeInstaller{}},
	})
	return authenticatedHTTPClient(t, handler), db, cipher
}

func authenticatedHTTPClient(t *testing.T, handler http.Handler) nodeHTTPClient {
	t.Helper()
	client := nodeHTTPClient{handler: handler, origin: nodeTestOrigin}
	const credentials = `{"username":"admin","password":"correct horse battery staple"}`
	client.request(t, "POST", "/api/setup", credentials, http.StatusCreated, "")
	login := client.request(t, "POST", "/api/session", credentials, http.StatusCreated, "")
	var session contracts.SessionResponse
	cookies := login.Result().Cookies()
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRFToken == "" || len(cookies) != 1 || cookies[0].Name != SessionCookieName {
		t.Fatal("login did not issue an administrator session and CSRF token")
	}
	client.cookie, client.csrf = cookies[0], session.CSRFToken
	return client
}

func TestStandaloneOmitsManagedNodeRoutes(t *testing.T) {
	client := nodeHTTPClient{handler: NewRouter(RouterOptions{})}
	for _, path := range []string{"/api/nodes", "/api/nodes/node-a/resources", "/api/nodes/node-a/ports/8001"} {
		client.request(t, "GET", path, nil, http.StatusNotFound, "")
	}
	for _, path := range []string{nodeidentity.EnrollmentPath, nodeInvitations, "/api/nodes/node-a/rotate", "/api/nodes/node-a/revoke", "/api/nodes/node-a/heartbeat"} {
		client.request(t, "POST", path, "{}", http.StatusNotFound, "")
	}
}

func TestManagedNodeRoutesRequireAdminAndStrictInputs(t *testing.T) {
	admin, db, _ := newNodeHTTPClient(t)
	anonymous := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	for _, path := range []string{"/api/nodes", "/api/nodes/node-a/resources?generation=1", "/api/nodes/node-a/ports/8001?generation=1"} {
		anonymous.request(t, "GET", path, nil, http.StatusUnauthorized, "UNAUTHENTICATED")
	}
	foreign, untrusted := admin, admin
	foreign.origin, untrusted.csrf = "https://other.example.com", "wrong"
	for _, path := range []string{nodeInvitations, "/api/nodes/node-a/rotate", "/api/nodes/node-a/revoke", "/api/nodes/node-a/heartbeat"} {
		anonymous.request(t, "POST", path, "{}", http.StatusForbidden, "INVALID_CSRF")
		foreign.request(t, "POST", path, "{}", http.StatusForbidden, "INVALID_ORIGIN")
		untrusted.request(t, "POST", path, "{}", http.StatusForbidden, "INVALID_CSRF")
	}
	for _, body := range []string{`{"credential":"untrusted"}`, `{} {}`, `{"id":"` + strings.Repeat("x", 16<<10) + `"}`} {
		admin.request(t, "POST", nodeInvitations, body, http.StatusBadRequest, "INVALID_JSON")
		anonymous.request(t, "POST", nodeidentity.EnrollmentPath, body, http.StatusBadRequest, "INVALID_JSON")
	}
	valid := nodes.Registration{ID: "node-a", Address: nodeTestAddress, FailureDomain: "zone-a", Fingerprint: strings.Repeat("a", 64)}
	for _, field := range []string{"reserved", "public", "loopback", "name", "fingerprint"} {
		input := valid
		switch field {
		case "reserved":
			input.ID = "local"
		case "public":
			input.Address = "192.0.2.1:9443"
		case "loopback":
			input.Address = "127.0.0.1:9443"
		case "name":
			input.FailureDomain = "invalid zone"
		case "fingerprint":
			input.Fingerprint = "not-a-fingerprint"
		}
		admin.request(t, "POST", nodeInvitations, input, http.StatusBadRequest, "INVALID_NODE")
	}
	for _, suffix := range []string{"", "?generation=1&generation=2", "?generation=9223372036854775808", "?generation=01"} {
		admin.request(t, "GET", "/api/nodes/node-a/resources"+suffix, nil, http.StatusBadRequest, "INVALID_NODE")
	}
	admin.request(t, "GET", "/api/nodes/node-a/ports/22?generation=1", nil, http.StatusBadRequest, "INVALID_NODE")
	admin.request(t, "POST", "/api/nodes/missing/revoke", `{"generation":1}`, http.StatusNotFound, "NODE_NOT_FOUND")
	if list, err := db.ListNodes(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("invalid requests persisted nodes: count=%d, err=%v", len(list), err)
	}
}

// Invitation and grant endpoints each have one intentionally sensitive
// field. A positive allowlist also covers future additions to storage structs.
func requireNodeFields(t *testing.T, w *httptest.ResponseRecorder, keys ...string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil || len(fields) != len(keys) {
		t.Fatalf("unexpected node response fields, expected %v", keys)
	}
	for _, key := range keys {
		if fields[key] == nil {
			t.Fatalf("node response missing %s", key)
		}
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("sensitive node response was cacheable")
	}
}

func TestManagedNodeInvitationEnrollmentRotationAndRevocation(t *testing.T) {
	admin, db, _ := newNodeHTTPClient(t)
	// Enrollment is the only public exchange. It uses a pinned Agent key
	// and a single-use invitation in place of browser credentials.
	agent := nodeHTTPClient{handler: admin.handler}
	newKey := func() nodeidentity.KeyPair {
		pair, err := nodeidentity.NewAgent("node-a", nodeTestAddress, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	original, replacement := newKey(), newKey()
	registration := nodes.Registration{ID: "node-a", Address: nodeTestAddress, FailureDomain: "zone-a", Fingerprint: nodeidentity.Fingerprint(original.Certificate)}
	issue := func(path string, input any, generation int64) nodes.Invitation {
		t.Helper()
		w := admin.request(t, "POST", path, input, http.StatusCreated, "")
		requireNodeFields(t, w, "nodeId", "generation", "token", "expiresAt")
		var invite nodes.Invitation
		if err := json.Unmarshal(w.Body.Bytes(), &invite); err != nil || invite.NodeID != registration.ID || invite.Generation != generation || !time.Now().Before(invite.ExpiresAt) {
			t.Fatal("invalid invitation binding or expiry")
		}
		id, gen, err := nodeidentity.ParseToken(invite.Token)
		if err != nil || id != registration.ID || gen != generation {
			t.Fatal("token does not match its invitation")
		}
		return invite
	}
	sign := func(key nodeidentity.KeyPair, invitation nodes.Invitation) nodeidentity.Enrollment {
		t.Helper()
		input, err := key.Enroll(invitation.NodeID, invitation.Generation, invitation.Token)
		if err != nil {
			t.Fatal(err)
		}
		return input
	}
	deny := func(input nodeidentity.Enrollment) {
		t.Helper()
		w := agent.request(t, "POST", nodeidentity.EnrollmentPath, input, http.StatusForbidden, "ENROLLMENT_DENIED")
		requireNodeFields(t, w, "error")
		if strings.Contains(w.Body.String(), input.Token) || strings.Contains(w.Body.String(), registration.Fingerprint) {
			t.Fatal("denied enrollment revealed invitation or identity")
		}
	}
	enroll := func(key nodeidentity.KeyPair, input nodeidentity.Enrollment) {
		t.Helper()
		w := agent.request(t, "POST", nodeidentity.EnrollmentPath, input, http.StatusOK, "")
		requireNodeFields(t, w, "nodeId", "generation", "managerCertificate")
		var grant nodeidentity.Grant
		if err := json.Unmarshal(w.Body.Bytes(), &grant); err != nil || grant.Generation != input.Generation || grant.NodeID != input.NodeID {
			t.Fatal("grant was not bound to the enrolled Agent")
		}
		if _, err := nodeidentity.PeerTLS(grant.NodeID, nodeTestAddress, grant.Generation, key, grant.ManagerCertificate, true, time.Now()); err != nil {
			t.Fatalf("Agent cannot verify granted Manager identity: %v", err)
		}
	}
	first := issue(nodeInvitations, registration, 1)
	admin.request(t, "POST", nodeInvitations, registration, http.StatusConflict, "NODE_CONFLICT")
	request := sign(original, first)
	forged := request
	forged.Proof = bytes.Repeat([]byte{0}, len(request.Proof))
	deny(forged)
	deny(sign(replacement, first))
	wrong := first
	var err error
	wrong.Token, err = nodeidentity.NewToken(first.NodeID, first.Generation)
	if err != nil {
		t.Fatal(err)
	}
	deny(sign(original, wrong))
	enroll(original, request)
	deny(request)

	active, err := db.GetNode(t.Context(), first.NodeID)
	if err != nil || active.State != "active" || len(active.Credential.Ciphertext) == 0 {
		t.Fatalf("registration did not persist an encrypted credential: %v", err)
	}
	w := admin.request(t, "GET", "/api/nodes", nil, http.StatusOK, "")
	requireNodeFields(t, w, "nodes")
	for _, secret := range []string{first.Token, base64.StdEncoding.EncodeToString(active.AgentCert), base64.StdEncoding.EncodeToString(active.Credential.Ciphertext), "credential", "nonce", "seed", "invitationDigest"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("inventory exposed a secret or raw certificate")
		}
	}
	second := issue("/api/nodes/node-a/rotate", map[string]any{"generation": 1, "fingerprint": nodeidentity.Fingerprint(replacement.Certificate)}, 2)
	deny(request)
	deny(sign(original, second))
	next := sign(replacement, second)
	enroll(replacement, next)
	admin.request(t, "POST", "/api/nodes/node-a/revoke", `{"generation":1}`, http.StatusConflict, "NODE_CONFLICT")
	admin.request(t, "POST", "/api/nodes/node-a/revoke", `{"generation":2}`, http.StatusNoContent, "")
	deny(next)
	admin.request(t, "POST", "/api/nodes/node-a/heartbeat", `{"generation":2}`, http.StatusServiceUnavailable, "NODE_UNAVAILABLE")
	revoked, err := db.GetNode(t.Context(), first.NodeID)
	if err != nil || revoked.State != "revoked" || len(revoked.Credential.Ciphertext) != 0 || len(revoked.AgentCert) != 0 {
		t.Fatalf("revocation retained trust material: %v", err)
	}
}

func TestOfflineRemoteNodeLeavesStandaloneRoutesAvailable(t *testing.T) {
	admin, db, cipher := newNodeHTTPClient(t)
	// Seed an Agent whose last heartbeat and certificates have expired.
	// Peer validation fails locally, before any network connection is made.
	ctx := t.Context()
	then := time.Now().Add(-2 * 365 * 24 * time.Hour)
	agent, err := nodeidentity.NewAgent("offline", nodeTestAddress, then)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := nodeidentity.NewManager("offline", 1, then)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(manager)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := cipher.Encrypt("node:offline", "mtls:1", payload)
	if err != nil {
		t.Fatal(err)
	}
	n := store.ManagedNode{ID: "offline", Address: nodeTestAddress, FailureDomain: "zone-b", Fingerprint: nodeidentity.Fingerprint(agent.Certificate), ExpiresAt: then.Add(time.Minute)}
	digest := nodeidentity.Digest("used-test-invitation")
	if _, err := db.InviteNode(ctx, n, digest, then); err != nil {
		t.Fatal(err)
	}
	if err := db.EnrollNode(ctx, n.ID, 1, digest, agent.Certificate, envelope, then); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordNodeHeartbeat(ctx, n.ID, 1, then); err != nil {
		t.Fatal(err)
	}
	w := admin.request(t, "GET", "/api/nodes", nil, http.StatusOK, "")
	var list struct{ Nodes []nodes.Status }
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Nodes) != 1 || list.Nodes[0].State != "active" || list.Nodes[0].Online || list.Nodes[0].LastSeen.IsZero() {
		t.Fatal("inventory did not mark a stale Agent offline")
	}
	admin.request(t, "GET", "/api/nodes/offline/resources?generation=1", nil, http.StatusServiceUnavailable, "NODE_UNAVAILABLE")
	admin.request(t, "GET", "/api/nodes/offline/ports/8001?generation=1", nil, http.StatusServiceUnavailable, "NODE_UNAVAILABLE")
	w = admin.request(t, "GET", "/api/host/resources", nil, http.StatusOK, "")
	var resources contracts.HostResources
	if err := json.Unmarshal(w.Body.Bytes(), &resources); err != nil || resources.CPUCores != 4 {
		t.Fatal("standalone host provider was unavailable")
	}
	admin.request(t, "POST", "/api/projects", projectDraftFixture(), http.StatusAccepted, "")
	admin.request(t, "GET", "/api/projects", nil, http.StatusOK, "")
	admin.request(t, "GET", "/api/projects/standalone-project", nil, http.StatusOK, "")
	if d, err := db.GetProjectDeployment(ctx, "standalone-project"); err != nil || d != contracts.LocalDeployment() {
		t.Fatalf("changed standalone project placement: %v", err)
	}
}

func TestRetiredClusterLoginRoutesAreAbsent(t *testing.T) {
	client, _, _ := newNodeHTTPClient(t)
	for _, path := range []string{
		"/api/elastic/auth/social",
		"/api/elastic/auth/social/wechat",
		"/api/ha/servers/0123456789abcdef0123456789abcdef/auth/login-report",
		"/api/ha/servers/0123456789abcdef0123456789abcdef/auth/social/wechat",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			client.request(t, method, path, nil, http.StatusNotFound, "")
		}
	}
}
