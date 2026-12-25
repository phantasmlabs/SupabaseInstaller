//go:build integration

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"supabase-manager/apps/provisioner/internal/compose"
	"testing"

	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
)

// Exercise the actual downloaded files and publication path without starting
// containers. The first generation is deliberately the offline legacy fixture.
func TestSelectedReleaseUpgrade(t *testing.T) {
	if os.Getenv("SBI_TEMPLATE_SNAPSHOT") == "" {
		t.Skip("select a verified release")
	}
	snapshot, err := officialtemplate.SelectedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backend := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	cfg := baseConfig()
	if _, err := backend.Reconcile(t.Context(), reconcileRequest(cfg, 0, 1)); err != nil {
		t.Fatal(err)
	}
	dir, _ := root.ProjectPath("bee")
	user := filepath.Join(dir, "volumes/functions/hello/index.ts")
	if err := os.MkdirAll(filepath.Dir(user), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(user, []byte("user code"), 0600); err != nil {
		t.Fatal(err)
	}
	backend.UseIntegrationTemplate(snapshot)
	timeout, memory := 123000, 321
	cfg.Functions.WorkerTimeoutMs = &timeout
	cfg.Functions.MemoryLimitMb = &memory
	req := reconcileRequest(cfg, 1, 2)
	req.ForceRecreate = true
	if _, err := backend.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"volumes/realtime/docker-entrypoint.sh", "volumes/db/roles.sql", "volumes/db/privileges.sql", "volumes/functions/main/events/index.ts", "volumes/functions/deno.jsonc"} {
		if data, ok := snapshot.Files[name]; ok && string(mustReadRuntime(t, filepath.Join(dir, name))) != string(data) {
			t.Errorf("missing managed update %s", name)
		}
	}
	worker := string(mustReadRuntime(t, filepath.Join(dir, "volumes/functions/main/index.ts")))
	if !strings.Contains(worker, "123000") || !strings.Contains(worker, "321") || string(mustReadRuntime(t, user)) != "user code" {
		t.Fatal("worker limits or user function lost")
	}
}

type releaseRunner struct{ fakeReconcileRunner }

func (*releaseRunner) CheckStorageRLS(context.Context, compose.ProjectRef) error { return nil }

func TestReviewedReleaseDeployment(t *testing.T) {
	cache := os.Getenv("SBI_RELEASE_CACHE")
	if cache == "" {
		t.Skip("select the reviewed release cache")
	}
	source, err := officialtemplate.New(cache, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backend := NewBackend(root, &releaseRunner{}, &sequenceInspector{})
	backend.templates = officialtemplate.DeployedSource{Source: source}
	cfg := baseConfig()
	old, err := backend.templates.Resolve(t.Context(), "self-hosted/v0.8.6", false)
	if err != nil {
		t.Fatal(err)
	}
	backend.UseIntegrationTemplate(old)
	if _, err := backend.Reconcile(t.Context(), reconcileRequest(cfg, 0, 1)); err != nil {
		t.Fatal(err)
	}
	backend.templates = officialtemplate.DeployedSource{Source: source}
	upgrade := reconcileRequest(cfg, 1, 2)
	upgrade.ForceRecreate = true
	if _, err := backend.Reconcile(t.Context(), upgrade); err != nil {
		t.Fatal(err)
	}
	current, err := root.CurrentRuntimeGeneration("bee")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(current.ComposeFile)
	if err != nil || !strings.Contains(string(raw), "supabase/postgres:17.6.1.136@sha256:") {
		t.Fatal("missing reviewed postgres digest", err)
	}
	req := reconcileRequest(cfg, 2, 3)
	req.ForceRecreate = true
	if _, err := backend.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
}
