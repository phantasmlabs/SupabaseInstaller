package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
)

type nodeBackend struct {
	root  *projectfs.Root
	calls int
	fail  bool
}

func (b *nodeBackend) Reconcile(_ context.Context, r contracts.ReconcileProjectRequest) (contracts.ReconcileProjectResponse, error) {
	b.calls++
	if r.IdempotencyKey == "" {
		return contracts.ReconcileProjectResponse{}, errors.New("missing idempotency key")
	}
	_, err := b.root.UpdateMetadata(r.Slug, func(m *projectfs.Metadata) error {
		if !b.fail {
			m.ProjectID = r.ProjectID
			m.ProjectName = r.ProjectName
			m.Revision++
		}
		return nil
	})
	if b.fail {
		err = errors.New("simulated first install failure")
	}
	return contracts.ReconcileProjectResponse{ProjectID: r.ProjectID, OperationID: r.OperationID}, err
}
func (b *nodeBackend) Inspect(_ context.Context, r contracts.InspectProjectRequest) (contracts.InspectProjectResponse, error) {
	b.calls++
	return contracts.InspectProjectResponse{ProjectID: r.ProjectID, Health: contracts.HealthHealthy}, nil
}
func (b *nodeBackend) Lifecycle(_ context.Context, r contracts.LifecycleRequest) error {
	b.calls++
	if r.Action == contracts.LifecycleDeleteData {
		return b.root.DeleteProjectData(r.Slug)
	}
	return nil
}

type testNode struct {
	handler http.Handler
	backend *nodeBackend
}

func runtimeNode(t *testing.T) *testNode {
	t.Helper()
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	backend := &nodeBackend{root: root}
	runtime := NewNodeRuntime(Options{Backend: backend, ProjectFS: root}, "n", false)
	return &testNode{nodeapi.NewAgentHandler("n", 5, nil, root.BasePath(), runtime, false), backend}
}

func (n *testNode) call(t *testing.T, method, path string, input any, install bool, modify func(*http.Request), want int) string {
	t.Helper()
	data, _ := json.Marshal(input)
	r := httptest.NewRequest(method, "https://10.0.0.5:9443/internal/v1/"+path, bytes.NewReader(data))
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
	r.Header.Set(nodeapi.IDHeader, "n")
	r.Header.Set(nodeapi.GenerationHeader, "5")
	r.Header.Set(nodeapi.TopologyHeader, "1")
	r.Header.Set(nodeapi.ProjectHeader, "p")
	r.Header.Set(nodeapi.SlugHeader, "bee")
	if install {
		r.Header.Set(nodeapi.InstallHeader, "1")
	}
	if modify != nil {
		modify(r)
	}
	w := httptest.NewRecorder()
	n.handler.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s got %d want %d", path, w.Code, want)
	}
	return w.Body.String()
}
func nodeInstall() contracts.ReconcileProjectRequest {
	return contracts.ReconcileProjectRequest{ProjectID: "p", Slug: "bee", ProjectName: "Bee", OperationID: "install"}
}

func TestNodeBindingRejectsWrongIdentitiesBeforeBackend(t *testing.T) {
	n := runtimeNode(t)
	input := nodeInstall()
	for _, change := range []struct {
		key, value string
		status     int
	}{
		{nodeapi.IDHeader, "other", 403}, {nodeapi.GenerationHeader, "4", 403}, {nodeapi.TopologyHeader, "2", 403},
		{nodeapi.ProjectHeader, "other", 400}, {nodeapi.SlugHeader, "other", 400}, {nodeapi.SlugHeader, "../bee", 409},
	} {
		n.call(t, "POST", "projects/reconcile", input, true, func(r *http.Request) { r.Header.Set(change.key, change.value) }, change.status)
	}
	n.call(t, "POST", "projects/reconcile", input, true, func(r *http.Request) { r.TLS = nil }, 403)
	n.call(t, "POST", "projects/reconcile", input, false, nil, 409)
	for _, mode := range []contracts.InitializationMode{"restore", "standby_clone", "rejoin", "unknown"} {
		other := input
		other.InitializationMode = mode
		n.call(t, "POST", "projects/reconcile", other, true, nil, 400)
	}
	n.call(t, "POST", "nginx/certificates/stage", nil, false, nil, 404)
	if n.backend.calls != 0 {
		t.Fatal("unbound requests reached runtime")
	}
	bindings, _ := filepath.Glob(filepath.Join(n.backend.root.BasePath(), ".node-bindings", "*.json"))
	if len(bindings) != 0 {
		t.Fatal("rejected input created a binding")
	}
	physical := physicalSlug("n", "p", "bee")
	if physical == physicalSlug("m", "p", "bee") || physical == physicalSlug("n", "another", "bee") || physical == "bee" {
		t.Fatal("runtime names collide")
	}
	path, _ := n.backend.root.ProjectPath(physical)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	n.call(t, "POST", "projects/reconcile", input, true, nil, 409)
	if n.backend.calls != 0 {
		t.Fatal("claimed an existing workspace")
	}
}

func TestNodeBindingSurvivesRetryDeletionAndRestart(t *testing.T) {
	n := runtimeNode(t)
	input := nodeInstall()
	n.backend.fail = true
	n.call(t, "POST", "projects/reconcile", input, true, nil, 422)
	n.backend.fail = false
	input.OperationID = "second"
	n.call(t, "POST", "projects/reconcile", input, true, nil, 200)
	check := contracts.InspectProjectRequest{ProjectID: "p", Slug: "bee"}
	n.call(t, "POST", "projects/inspect", check, false, nil, 200)
	n.call(t, "GET", "projects/other/functions", nil, false, nil, 409)
	_, release, err := lockClaim(n.backend.root, "n", "p", "bee")
	if err != nil {
		t.Fatal(err)
	}
	n.call(t, "POST", "projects/inspect", check, false, nil, 409)
	body := n.call(t, "POST", "projects/bee/workspace/cleanup", contracts.WorkspaceCleanupOptions{}, false, nil, 409)
	release()
	var envelope contracts.ErrorEnvelope
	if json.Unmarshal([]byte(body), &envelope) != nil || envelope.Error.Code != "WORKSPACE_BUSY" {
		t.Fatalf("cleanup lock conflict: %s", body)
	}
	del := contracts.LifecycleRequest{ProjectID: "p", Slug: "bee", ProjectName: "Bee", ConfirmProjectName: "wrong", Action: contracts.LifecycleDeleteData, OperationID: "delete"}
	n.call(t, "POST", "projects/lifecycle", del, false, nil, 400)
	del.ConfirmProjectName = "Bee"
	n.call(t, "POST", "projects/lifecycle", del, false, nil, 202)
	// Recreate the handler to demonstrate that a tombstone is persistent.
	n.handler = nodeapi.NewAgentHandler("n", 5, nil, n.backend.root.BasePath(), NewNodeRuntime(Options{ProjectFS: n.backend.root, Backend: n.backend}, "n", false), false)
	n.call(t, "POST", "projects/reconcile", input, true, nil, 409)
	n.call(t, "POST", "projects/lifecycle", del, false, nil, 202)
	if n.backend.calls != 4 {
		t.Fatalf("expected two installs, one inspection and one deletion, got %d", n.backend.calls)
	}
}

func TestNodeBindingRefusesMissingOrForeignMetadata(t *testing.T) {
	n := runtimeNode(t)
	n.call(t, "POST", "projects/reconcile", nodeInstall(), true, nil, 200)
	physical := physicalSlug("n", "p", "bee")
	if _, err := n.backend.root.UpdateMetadata(physical, func(m *projectfs.Metadata) error { m.ProjectID = "different"; return nil }); err != nil {
		t.Fatal(err)
	}
	n.call(t, "POST", "projects/reconcile", nodeInstall(), true, nil, 409)
	if err := n.backend.root.DeleteProjectData(physical); err != nil {
		t.Fatal(err)
	}
	n.call(t, "POST", "projects/reconcile", nodeInstall(), true, nil, 409)
	path, _ := n.backend.root.ProjectPath(physical)
	if err := os.Symlink(t.TempDir(), path); err != nil {
		t.Fatal(err)
	}
	n.call(t, "POST", "projects/reconcile", nodeInstall(), true, nil, 409)
	if n.backend.calls != 1 {
		t.Fatal("runtime invoked after losing ownership")
	}
}

func TestMissingNodeWorkspaceRequiresUninstalledDraftForDeletion(t *testing.T) {
	n := runtimeNode(t)
	del := contracts.LifecycleRequest{ProjectID: "p", Slug: "bee", ProjectName: "Bee", ConfirmProjectName: "Bee", Action: contracts.LifecycleDeleteData, OperationID: "delete"}
	n.call(t, "POST", "projects/lifecycle", del, false, nil, 400)
	n.call(t, "POST", "projects/lifecycle", del, false, func(r *http.Request) { r.Header.Set(nodeapi.UninstalledHeader, "1") }, 202)
	n.call(t, "POST", "projects/reconcile", nodeInstall(), true, nil, 409)
	if n.backend.calls != 0 {
		t.Fatal("empty workspace reached runtime")
	}
}

func TestBackupNodeBindsEveryRequest(t *testing.T) {
	n := runtimeNode(t)
	n.call(t, "GET", "backups", nil, false, nil, 409)
	n.call(t, "POST", "projects/reconcile", nodeInstall(), true, nil, 200)
	n.call(t, "GET", "backups", nil, false, nil, 200)
	n.call(t, "GET", "backups/wal/another", nil, false, nil, 404)
	n.call(t, "GET", "backups", nil, false, func(r *http.Request) { r.Header.Set(nodeapi.GenerationHeader, "4") }, 403)
	n.call(t, "GET", "backups", nil, false, func(r *http.Request) { r.Header.Set(nodeapi.SlugHeader, "another") }, 409)
	n.call(t, "POST", "backups", nil, false, nil, 503)
	n.call(t, "POST", "backups/check", nil, false, nil, 503)
}

func (b *nodeBackend) LoginReport(_ context.Context, slug string) (contracts.LoginReport, error) {
	if slug != physicalSlug("n", "p", "bee") {
		return contracts.LoginReport{}, errTarget
	}
	return contracts.LoginReport{Days: []contracts.LoginDay{}}, nil
}
func TestNodeLoginReportBinding(t *testing.T) {
	n := runtimeNode(t)
	n.call(t, "POST", "projects/reconcile", nodeInstall(), true, nil, 200)
	n.call(t, "GET", "projects/bee/auth/login-report", nil, false, nil, 200)
	n.call(t, "GET", "projects/other/auth/login-report", nil, false, nil, 409)
	n.call(t, "POST", "projects/bee/auth/login-report", nil, false, nil, 409)
}
