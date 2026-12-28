//go:build integration

package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/backups"
	"supabase-manager/apps/manager/internal/configuration"
	"supabase-manager/apps/manager/internal/functions"
	"supabase-manager/apps/manager/internal/install"
	"supabase-manager/apps/manager/internal/lifecycle"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/ports"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	agent "supabase-manager/apps/provisioner/integration"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

type noLocalTransport struct{ t *testing.T }

func (n noLocalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	n.t.Errorf("remote operation called local endpoint %s", r.URL.Path)
	return nil, errors.New("local request forbidden")
}

func TestRemoteProjectRouting(t *testing.T) {
	ctx := t.Context()
	databasePath := filepath.Join(t.TempDir(), "manager.db")
	db, err := store.Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/v1/admin/users" || r.Header.Get("apikey") == "" || r.Header.Get("Authorization") != "Bearer "+r.Header.Get("apikey") {
			t.Error("GoTrue did not receive the bound runtime credential")
		}
		fmt.Fprint(w, `{"users":[{"id":"remote-user"}]}`)
	}))
	defer gateway.Close()
	port := gateway.Listener.Addr().(*net.TCPAddr).Port
	registry := nodes.New(db, cipher, port, port+8)
	endpoints := map[string]string{}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		endpoint, ok := endpoints[addr]
		if !ok {
			return nil, errors.New("unknown remote endpoint")
		}
		return (&net.Dialer{}).DialContext(ctx, network, endpoint)
	}
	registry.RouteIntegrationDial(dial)
	var rotateOnReply atomic.Bool
	enroll := func(id, address string, handler http.Handler) *httptest.Server {
		key, err := nodeidentity.NewAgent(id, address, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		inv, err := registry.Invite(ctx, nodes.Registration{ID: id, Address: address, FailureDomain: "az-" + id, Fingerprint: nodeidentity.Fingerprint(key.Certificate)})
		if err != nil {
			t.Fatal(err)
		}
		proof, err := key.Enroll(id, 1, inv.Token)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := registry.Enroll(ctx, proof)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := nodeidentity.PeerTLS(id, address, 1, key, grant.ManagerCertificate, true, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" || r.Header.Get("apikey") != "" || r.Header.Get("Cookie") != "" {
				t.Error("Manager credentials sent to Agent")
			}
			if id == "a" && r.URL.Path == "/internal/v1/projects/inspect" && rotateOnReply.Swap(false) {
				// Buffer a real successful response until its credential is retired.
				reply := httptest.NewRecorder()
				handler.ServeHTTP(reply, r)
				if reply.Code != http.StatusOK {
					t.Errorf("inspect before rotation: %d", reply.Code)
				}
				if _, err := registry.Rotate(ctx, id, 1, nodeidentity.Fingerprint([]byte("replacement"))); err != nil {
					t.Errorf("rotate before reply: %v", err)
				}
				for name, values := range reply.Header() {
					w.Header()[name] = values
				}
				w.WriteHeader(reply.Code)
				w.Write(reply.Body.Bytes())
				return
			}
			handler.ServeHTTP(w, r)
		}))
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.TLS = cfg
		srv.StartTLS()
		t.Cleanup(srv.Close)
		endpoints[address] = srv.Listener.Addr().String()
		return srv
	}
	a, b := agent.New(t, "a", 1, true), agent.New(t, "b", 1, false)
	sa := enroll("a", "10.1.1.1:9443", a.Handler)
	emptyB := agent.New(t, "b", 1, false)
	var emptyDisk atomic.Bool
	enroll("b", "10.2.1.1:9443", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if emptyDisk.Load() {
			emptyB.Handler.ServeHTTP(w, r)
			return
		}
		b.Handler.ServeHTTP(w, r)
	}))
	var sequence atomic.Int64
	id := func() string { return fmt.Sprintf("id-%d", sequence.Add(1)) }
	localHTTP := &http.Client{Transport: noLocalTransport{t}}
	local := provisioner.NewClient("http://local.invalid", "never-send-to-node", localHTTP)
	ops := operation.NewService(db, id, time.Now)
	projects := project.NewServiceWithCipher(db, id, time.Now, cipher)
	projects.Nodes = registry
	localPorts := ports.NewAllocatorWithContextProbe(db, port, port+8, ports.NetworkProbe{}, local)
	installer := install.NewOrchestrator(db, ops, localPorts, cipher, local, install.CryptoGenerator{Random: rand.Reader, Now: time.Now}, time.Now)
	installer.Nodes = registry
	lifecycleService := lifecycle.NewService(db, ops, local)
	lifecycleService.Nodes = registry
	config := configuration.NewOrchestrator(db, ops, localPorts, local, cipher, time.Now)
	config.Nodes = registry
	spool, err := functions.NewSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fn := functions.NewService(db, ops, spool, local, time.Now)
	fn.Nodes = registry
	gotrue := authadmin.New(db, cipher, localHTTP, nil)
	gotrue.Nodes = registry
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	authService := auth.NewService(db, hasher, rand.Reader, time.Now)
	backupService := backups.New(db, ops, local)
	backupService.Nodes = registry
	router := NewRouter(RouterOptions{Nodes: registry, Auth: AuthOptions{Service: authService, PublicOrigin: nodeTestOrigin, SecureCookies: true},
		Backups:       backupService,
		Projects:      ProjectOptions{Projects: projects, AuthAdmin: gotrue, Installer: installer, Inspector: local, Lifecycle: lifecycleService, ManagedTLS: local},
		Configuration: config, Functions: fn, Operations: ops, HostResources: local})
	admin := nodeHTTPClient{handler: router, origin: nodeTestOrigin}
	if _, err := authService.Bootstrap(ctx, "admin", "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	session, err := authService.Login(ctx, "admin", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	admin.cookie = &http.Cookie{Name: SessionCookieName, Value: session.Token}
	admin.csrf = session.CSRFToken
	for _, node := range []string{"a", "b"} {
		if err := registry.Heartbeat(ctx, node, 1); err != nil {
			t.Fatal(err)
		}
	}
	admin.request(t, "GET", "/api/ha/preflight", nil, 404, "")
	wait := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		var result struct{ ProjectID, OperationID string }
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.OperationID == "" {
			t.Fatal("missing operation ID")
		}
		until := time.Now().Add(15 * time.Second)
		for time.Now().Before(until) {
			op, err := ops.Get(ctx, result.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if op.Status == operation.Succeeded {
				return op.ProjectID
			}
			if op.Status == operation.Failed || op.Status == operation.RolledBack {
				t.Fatalf("operation %s failed at %s: %.350s", op.Type, op.CurrentStep, op.ErrorMessage)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("operation timeout")
		return ""
	}
	example, err := os.ReadFile("../../../../docs/examples/node-standalone.json")
	if err != nil {
		t.Fatal(err)
	}
	var draft contracts.ProjectDraft
	if err := decodeStrictJSON(bytes.NewReader(example), &draft); err != nil {
		t.Fatal(err)
	}
	ha := draft
	ha.Deployment.Mode = contracts.DeploymentModeHA
	admin.request(t, "POST", "/api/nodes/a/projects?generation=1", ha, 422, "DEPLOYMENT_UNAVAILABLE")
	plain := draft
	draft.Configuration.Services.Functions = true
	admin.request(t, "POST", "/api/nodes/a/projects?generation=2", draft, 503, "NODE_UNAVAILABLE")
	uploadTLS := func(method, path string, payload []byte, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := deploymentTLSRequest(t, method, path, payload)
		r.Header.Set("Origin", admin.origin)
		r.Header.Set("X-CSRF-Token", admin.csrf)
		r.AddCookie(admin.cookie)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("TLS %s got %d, want %d", path, w.Code, status)
		}
		return w
	}
	payload, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	uploadTLS("POST", "/api/nodes/b/projects?generation=1", payload, 422)
	aid := wait(uploadTLS("POST", "/api/nodes/a/projects?generation=1", payload, 202))
	// Initial planning must not reserve ports. An actual installation on A
	// subsequently excludes only that host, while C remains unreachable.
	// Local provisioning would make a backup of the wrong host. Neither
	// listing nor submitting a backup may even probe the local repository.
	history := admin.request(t, "GET", "/api/projects/"+aid+"/backups", nil, 200, "")
	var overview backups.Overview
	if json.Unmarshal(history.Body.Bytes(), &overview) != nil || !overview.Enabled || overview.Reason != "ready" || overview.WALUnavailable || len(overview.Jobs) != 0 {
		t.Fatalf("remote repository unavailable: %s", history.Body.String())
	}
	wait(admin.request(t, "POST", "/api/projects/"+aid+"/backups", "{}", 202, ""))
	history = admin.request(t, "GET", "/api/projects/"+aid+"/backups", nil, 200, "")
	if json.Unmarshal(history.Body.Bytes(), &overview) != nil || len(overview.Jobs) != 1 || overview.Jobs[0].Backup == nil || overview.Jobs[0].Backup.ProjectID != aid || overview.Jobs[0].Backup.Slug != draft.Slug {
		t.Fatalf("wrong remote backup: %s", history.Body.String())
	}
	if a.Stages.Load() != 1 || b.Stages.Load() != 0 {
		t.Fatal("TLS staged on wrong node")
	}
	if a.Calls.Load() == 0 || b.Calls.Load() != 0 {
		t.Fatal("installation reached wrong node")
	}
	plain.Name, plain.Slug = "Fox", "fox"
	bid := wait(admin.request(t, "POST", "/api/nodes/b/projects?generation=1", plain, 202, ""))
	for node, pid := range map[string]string{"a": aid, "b": bid} {
		mapped := admin.request(t, "GET", "/api/nodes/"+node+"/projects", nil, 200, "")
		var refs struct{ Projects []map[string]string }
		if err := json.Unmarshal(mapped.Body.Bytes(), &refs); err != nil || len(refs.Projects) != 1 || len(refs.Projects[0]) != 2 || refs.Projects[0]["id"] != pid {
			t.Fatal("wrong node project list")
		}
		mapping, err := db.ResolveTarget(ctx, pid, "")
		if err != nil || mapping.Deployment.NodeID != node || mapping.NodeGeneration != 1 {
			t.Fatalf("placement %v %v", mapping, err)
		}
		snapshot, err := db.GetConfiguration(ctx, pid)
		if err != nil || snapshot.Configuration.Network.APIPort != port {
			t.Fatalf("different API port on %s: %d, %v", node, snapshot.Configuration.Network.APIPort, err)
		}
	}
	beforeB := b.Calls.Load()
	path := "/api/projects/" + aid
	admin.request(t, "GET", path, nil, 200, "")
	for _, action := range []string{"stop", "start", "restart"} {
		wait(admin.request(t, "POST", path+"/"+action, nil, 202, ""))
	}
	admin.request(t, "GET", path+"/auth/users", nil, 200, "")
	wait(admin.request(t, "POST", path+"/runtime/sync", nil, 202, ""))
	wait(uploadTLS("PATCH", path+"/configuration/network/tls", nil, 202))
	uploadTLS("PATCH", "/api/projects/"+bid+"/configuration/network/tls", nil, 422)
	if a.Stages.Load() != 2 || b.Stages.Load() != 0 {
		t.Fatal("TLS update crossed nodes")
	}
	p, err := projects.Get(ctx, aid)
	if err != nil {
		t.Fatal(err)
	}
	deploy := func(path string) {
		t.Helper()
		var err error
		archive := bytes.NewBuffer(nil)
		zw := zip.NewWriter(archive)
		f, _ := zw.Create("index.ts")
		fmt.Fprintln(f, "Deno.serve(() => new Response('hello'))")
		if err = zw.Close(); err != nil {
			t.Fatal(err)
		}
		body := new(bytes.Buffer)
		form := multipart.NewWriter(body)
		part, _ := form.CreateFormFile("archive", "hello.zip")
		part.Write(archive.Bytes())
		form.Close()
		r := httptest.NewRequest("POST", nodeTestOrigin+path+"/functions/hello", body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r.Header.Set("Origin", admin.origin)
		r.Header.Set("X-CSRF-Token", admin.csrf)
		r.AddCookie(admin.cookie)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, r)
		if out.Code != 202 {
			t.Fatalf("deploy status %d", out.Code)
		}
		wait(out)
		list := admin.request(t, "GET", path+"/functions", nil, 200, "")
		if !bytes.Contains(list.Body.Bytes(), []byte("hello")) {
			t.Fatal("published function missing")
		}
	}
	deploy(path)
	admin.request(t, "GET", path+"/functions/hello/logs", nil, 200, "")
	admin.request(t, "POST", path+"/functions/logs/clear", nil, 200, "")
	admin.request(t, "POST", path+"/workspace/cleanup", map[string]bool{}, 200, "")
	files, err := filepath.Glob(filepath.Join(a.Root, "remote-*", "project.json"))
	if err != nil || len(files) != 1 || b.Calls.Load() != beforeB {
		t.Fatal("crossed project identity")
	}
	queued, err := lifecycleService.Queue(ctx, p, lifecycle.ActionRestart, "")
	if err != nil {
		t.Fatal(err)
	}
	_, route, err := projects.Resolve(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	rotateOnReply.Store(true)
	_, err = route.Client.Inspect(ctx, contracts.InspectProjectRequest{ProjectID: p.ID, Slug: p.Slug})
	if rotateOnReply.Load() || !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("accepted response from retired credential: %v", err)
	}
	oldCalls := a.Calls.Load()
	if _, err = lifecycleService.Run(ctx, p, lifecycle.ActionRestart, queued); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("replayed old generation: %v", err)
	}
	if a.Calls.Load() != oldCalls {
		t.Fatal("retired worker reached Agent")
	}
	sa.Close()
	admin.request(t, "GET", "/api/projects", nil, 200, "")
	admin.request(t, "POST", path+"/restart", nil, 422, "DEPLOYMENT_UNAVAILABLE")
	pathB := "/api/projects/" + bid
	// Same peer, same identity, but both the data and the Agent's local
	// ownership records have vanished. Neither retry nor delete can infer
	// an empty deployment from that.
	emptyDisk.Store(true)
	original, err := projects.Get(ctx, bid)
	if err != nil {
		t.Fatal(err)
	}
	if op, err := installer.Install(ctx, original); err == nil || op.Status != operation.Failed || op.CurrentStep != "RECONCILE_RUNTIME" {
		t.Fatalf("unexpected retry on empty disk: %s %s %v", op.Status, op.CurrentStep, err)
	}
	admin.request(t, "DELETE", pathB, map[string]string{"mode": "data", "confirmation": "Fox"}, 422, "DELETE_FAILED")
	if _, err := db.GetProject(ctx, bid); err != nil || emptyB.Calls.Load() != 0 {
		t.Fatal("empty disk changed an installed project")
	}
	emptyDisk.Store(false)
	wait(admin.request(t, "POST", pathB+"/restart", nil, 202, ""))
	services := plain.Configuration.Services
	services.Functions = true
	wait(admin.request(t, "PATCH", pathB+"/configuration/services", map[string]any{"value": services}, 202, ""))
	deploy(pathB)
	if a.Calls.Load() != oldCalls {
		t.Fatal("offline peer received other project's actions")
	}
	admin.request(t, "DELETE", "/api/projects/"+bid, map[string]string{"mode": "data", "confirmation": "Fox"}, 204, "")
	if _, err := db.GetProject(ctx, bid); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("remote metadata not deleted")
	}
}
