package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/proxy"
	"supabase-manager/apps/provisioner/internal/render"
	"supabase-manager/internal/contracts"
)

type refreshFallbackTemplateSource struct {
	snapshot officialtemplate.Snapshot
	calls    []struct {
		ref     string
		refresh bool
	}
	fallbackErr error
}

func (s *refreshFallbackTemplateSource) Resolve(_ context.Context, ref string, refresh bool) (officialtemplate.Snapshot, error) {
	s.calls = append(s.calls, struct {
		ref     string
		refresh bool
	}{ref: ref, refresh: refresh})
	if refresh {
		return officialtemplate.Snapshot{}, &officialtemplate.RateLimitError{Reset: time.Date(2026, 9, 4, 1, 53, 34, 0, time.UTC)}
	}
	if s.fallbackErr != nil {
		return officialtemplate.Snapshot{}, s.fallbackErr
	}
	return s.snapshot, nil
}

func TestReconcileRecreatesOnlyAffectedService(t *testing.T) {
	cases := []struct {
		name   string
		change func(*contracts.ProjectConfiguration)
		want   []string
	}{
		{name: "smtp", change: func(c *contracts.ProjectConfiguration) { c.Auth.SMTP.SenderName = "Bee" }, want: []string{"auth"}},
		{name: "auth rate limits", change: func(c *contracts.ProjectConfiguration) { c.Auth.RateLimits.EmailSent = 42 }, want: []string{"auth"}},
		{name: "google oauth", change: func(c *contracts.ProjectConfiguration) {
			c.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"google": {Enabled: false}}
		}, want: []string{"auth"}},
		{name: "functions environment", change: func(c *contracts.ProjectConfiguration) {
			c.Functions.DefaultJWTVerification = !c.Functions.DefaultJWTVerification
		}, want: []string{"functions"}},
		{name: "storage backend", change: func(c *contracts.ProjectConfiguration) { c.Storage.Backend = contracts.StorageBackendS3 }, want: []string{"storage"}},
		{name: "site URL", change: func(c *contracts.ProjectConfiguration) { c.General.SiteURL = "https://new.example.com" }, want: []string{"auth", "studio", "api-gw"}},
		{name: "auth site URL", change: func(c *contracts.ProjectConfiguration) { c.General.AuthSiteURL = "https://app.example.com" }, want: []string{"auth"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, err := projectfs.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runner := &fakeReconcileRunner{}
			backend := NewBackend(root, runner, &sequenceInspector{})
			first := reconcileRequest(baseConfig(), 0, 1)
			if _, err := backend.Reconcile(context.Background(), first); err != nil {
				t.Fatalf("initial reconcile: %v", err)
			}
			next := baseConfig()
			tc.change(&next)
			result, err := backend.Reconcile(context.Background(), reconcileRequest(next, 1, 2))
			if err != nil {
				t.Fatalf("update reconcile: %v", err)
			}
			want := append(append([]string(nil), tc.want...), "function-log-collector")
			if !equalStrings(runner.recreated, want) {
				t.Fatalf("recreated = %#v, want %#v", runner.recreated, want)
			}
			if !equalStrings(result.RecreatedServices, want) {
				t.Fatalf("result recreated = %#v, want %#v", result.RecreatedServices, want)
			}
		})
	}
}

func TestRuntimeProfileAppliesToNewAndStoredTemplates(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backend := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	for i, upstream := range []bool{false, true, false} {
		backend.SetUseUpstreamResources(upstream)
		request := reconcileRequest(baseConfig(), int64(i), int64(i+1))
		request.ForceRecreate = i > 0
		if _, err := backend.Reconcile(context.Background(), request); err != nil {
			t.Fatal(err)
		}
		current, err := root.CurrentRuntimeFiles(request.Slug)
		if err != nil {
			t.Fatal(err)
		}
		published, err := os.ReadFile(current.ComposeFile)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := backend.renderStoredTemplate(request.Slug, render.Input{
			ProjectID: request.ProjectID, ProjectName: request.ProjectName, Slug: request.Slug, APIPort: request.APIPort,
			Configuration: request.Configuration, Secrets: request.Secrets, RuntimeSecrets: request.RuntimeSecrets,
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(published) != stored.Compose || strings.Contains(stored.Compose, "GHCRTS:") == upstream {
			t.Fatalf("runtime and stored template must both honor upstream=%t", upstream)
		}
	}
}

func TestOfficialRuntimeSyncPullsImagesAndRecreatesEveryEnabledService(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	initial := reconcileRequest(baseConfig(), 0, 1)
	if _, err := backend.Reconcile(context.Background(), initial); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	sync := reconcileRequest(baseConfig(), 1, 2)
	sync.ForceRecreate = true
	sync.PullImages = true
	result, err := backend.Reconcile(context.Background(), sync)
	if err != nil {
		t.Fatalf("official runtime sync: %v", err)
	}
	if runner.pulled != 1 {
		t.Fatalf("pull calls = %d, want 1", runner.pulled)
	}
	if runner.recreatedRuntime != 1 {
		t.Fatalf("full runtime recreates = %d, want 1", runner.recreatedRuntime)
	}
	if !equalStrings(result.RecreatedServices, result.EnabledServices) {
		t.Fatalf("result recreated = %#v, want every enabled service %#v", result.RecreatedServices, result.EnabledServices)
	}
	metadata, err := root.Metadata("bee")
	if err != nil || metadata.TemplateRef != "self-hosted/v0.0.0" || len(metadata.TemplateSHA256) != 64 {
		t.Fatalf("applied template metadata = %#v, %v", metadata, err)
	}
}

func TestOfficialRuntimeSyncFallsBackToCurrentVerifiedTemplate(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := fixtureTemplateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	source := &refreshFallbackTemplateSource{snapshot: snapshot}
	backend.templates = source
	sync := reconcileRequest(baseConfig(), 1, 2)
	sync.ForceRecreate, sync.PullImages = true, true
	if _, err := backend.Reconcile(context.Background(), sync); err != nil {
		t.Fatalf("runtime sync with cached current template: %v", err)
	}
	want := []struct {
		ref     string
		refresh bool
	}{{"self-hosted/latest", true}, {"self-hosted/v0.0.0", false}}
	if !reflect.DeepEqual(source.calls, want) {
		t.Fatalf("template resolves = %#v, want %#v", source.calls, want)
	}
}

func TestOfficialRuntimeSyncFailsWhenCurrentTemplateCacheIsUnavailable(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	source := &refreshFallbackTemplateSource{fallbackErr: os.ErrNotExist}
	backend.templates = source
	sync := reconcileRequest(baseConfig(), 1, 2)
	sync.ForceRecreate, sync.PullImages = true, true
	if _, err := backend.Reconcile(context.Background(), sync); err == nil {
		t.Fatal("runtime sync unexpectedly succeeded without a verified cached template")
	}
	if runner.pulled != 0 || runner.recreatedRuntime != 0 {
		t.Fatalf("runtime changed before template resolution: pull=%d recreate=%d", runner.pulled, runner.recreatedRuntime)
	}
}

func TestOfficialRuntimeSyncBlocksPostgresMajorUpgradeBeforePullingOrRecreating(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	current, err := root.CurrentRuntimeFiles("bee")
	if err != nil {
		t.Fatal(err)
	}
	compose, err := os.ReadFile(current.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current.ComposeFile, []byte(strings.Replace(string(compose), "supabase/postgres:17.6.1.136", "supabase/postgres:15.8.1.085", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	sync := reconcileRequest(baseConfig(), 1, 2)
	sync.ForceRecreate = true
	sync.PullImages = true
	_, err = backend.Reconcile(context.Background(), sync)
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "manual PostgreSQL major upgrade required (15 → 17)") {
		t.Fatalf("error = %v, want PostgreSQL major-upgrade block", err)
	}
	if runner.pulled != 0 || len(runner.recreated) != 0 {
		t.Fatalf("pull/recreate = %d/%v, want no Docker changes", runner.pulled, runner.recreated)
	}
}

func TestReconcileRejectsNonEmptyStorageLocationChangeBeforePublish(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{storageObjects: 1}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	changed := baseConfig()
	changed.Storage.LocalPath = "/srv/storage-v2"
	_, err = backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "Storage contains objects") {
		t.Fatalf("error = %v, want non-empty storage transition rejection", err)
	}
	if len(runner.recreated) != 0 {
		t.Fatalf("recreated=%v, want no recreate before rejection", runner.recreated)
	}
}

func TestReconcileAllowsEmptyStorageLocationChange(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	changed := baseConfig()
	changed.Storage.Endpoint = "https://objects.example.com"
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2)); err != nil {
		t.Fatalf("empty storage transition: %v", err)
	}
	if runner.storageCountCalls != 1 {
		t.Fatalf("storage count calls=%d, want 1", runner.storageCountCalls)
	}
}

func TestReconcileDoesNotQueryStorageWhenLocationUnchanged(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{storageCountError: errors.New("must not query")}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 1, 2)); err != nil {
		t.Fatalf("unchanged storage reconcile: %v", err)
	}
	if runner.storageCountCalls != 0 {
		t.Fatalf("storage count calls=%d, want 0", runner.storageCountCalls)
	}
}

func TestReconcileRejectsNonEmptyStorageWhenPreviouslyDisabled(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{storageObjects: 1}
	backend := NewBackend(root, runner, &sequenceInspector{})
	initial := baseConfig()
	initial.Services.Storage = false
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(initial, 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	changed := baseConfig()
	changed.Storage.Bucket = "new-bucket"
	_, err = backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "Storage contains objects") {
		t.Fatalf("error=%v, want non-empty storage rejection", err)
	}
	if runner.storageCountCalls != 1 || runner.validated != 1 || len(runner.recreated) != 0 {
		t.Fatalf("side effects: count=%d validated=%d recreated=%v", runner.storageCountCalls, runner.validated, runner.recreated)
	}
}

func TestReconcileAllowsEmptyStorageWhenPreviouslyDisabled(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	initial := baseConfig()
	initial.Services.Storage = false
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(initial, 0, 1)); err != nil {
		t.Fatal(err)
	}
	changed := baseConfig()
	changed.Storage.Bucket = "new-bucket"
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2)); err != nil {
		t.Fatalf("empty transition: %v", err)
	}
	if runner.storageCountCalls != 1 {
		t.Fatalf("storage count calls=%d, want 1", runner.storageCountCalls)
	}
}

func TestReconcileRejectsUnavailableStorageObjectCountBeforePublish(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{storageCountError: errors.New("database unavailable")}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	changed := baseConfig()
	changed.Storage.Bucket = "new-bucket"
	_, err = backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "unable to determine object count") {
		t.Fatalf("error=%v, want unavailable count rejection", err)
	}
	if len(runner.recreated) != 0 {
		t.Fatalf("recreated=%v, want no recreate before rejection", runner.recreated)
	}
}

func TestReconcileFailsClosedWhenCurrentRuntimeGenerationIsCorrupt(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{storageObjects: 1}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	generationDir := filepath.Join(projectPathForTest(t, root), ".manager-runtime", "generations")
	beforeEntries := directoryEntries(t, generationDir)
	validated, upCalls := runner.validated, len(runner.up)
	projectPath, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(projectPath, ".manager-runtime", "current")
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("generations/missing", current); err != nil {
		t.Fatal(err)
	}
	changed := baseConfig()
	changed.Storage.Bucket = "new-bucket"
	_, err = backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "resolve previous runtime generation") {
		t.Fatalf("error=%v, want corrupt generation rejection", err)
	}
	if runner.storageCountCalls != 0 || len(runner.recreated) != 0 {
		t.Fatalf("storage count calls=%d recreated=%v, want no query/recreate", runner.storageCountCalls, runner.recreated)
	}
	if runner.validated != validated || len(runner.up) != upCalls || !reflect.DeepEqual(directoryEntries(t, generationDir), beforeEntries) {
		t.Fatalf("candidate side effects: validated=%d up=%d generations=%v", runner.validated, len(runner.up), directoryEntries(t, generationDir))
	}
	if target, readErr := os.Readlink(current); readErr != nil || target != "generations/missing" {
		t.Fatalf("current link=%q err=%v, want unchanged corrupt link", target, readErr)
	}
}

func TestReconcileFailsClosedWhenPreviousRuntimeEnvIsMissing(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	ref, err := root.CurrentRuntimeGeneration("bee")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ref.EnvFile); err != nil {
		t.Fatal(err)
	}
	changed := baseConfig()
	changed.Storage.Bucket = "new-bucket"
	_, err = backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "resolve previous runtime generation") {
		t.Fatalf("error=%v, want missing env rejection", err)
	}
	if runner.storageCountCalls != 0 || runner.validated != 1 || len(runner.recreated) != 0 {
		t.Fatalf("side effects: count=%d validated=%d recreated=%v", runner.storageCountCalls, runner.validated, runner.recreated)
	}
}

func TestReconcileRejectsCurrentRuntimeExternalTargetBeforeQuery(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	projectPath, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(projectPath, ".manager-runtime", "current")
	external := filepath.Join(root.BasePath(), "outside")
	if err := os.MkdirAll(external, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker-compose.yml", ".env"} {
		if err := os.WriteFile(filepath.Join(external, name), []byte("external"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside", current); err != nil {
		t.Fatal(err)
	}
	changed := baseConfig()
	changed.Storage.Bucket = "new-bucket"
	_, err = backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "resolve previous runtime generation") {
		t.Fatalf("error=%v, want external target rejection", err)
	}
	if runner.storageCountCalls != 0 || runner.validated != 1 || len(runner.recreated) != 0 {
		t.Fatalf("side effects: count=%d validated=%d recreated=%v", runner.storageCountCalls, runner.validated, runner.recreated)
	}
}

func TestReconcileRejectsSymlinkedGenerationDirectoryBeforeQuery(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	projectPath, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	runtimeRoot := filepath.Join(projectPath, ".manager-runtime")
	target, err := os.Readlink(filepath.Join(runtimeRoot, "current"))
	if err != nil {
		t.Fatal(err)
	}
	generation := filepath.Join(runtimeRoot, target)
	external := filepath.Join(root.BasePath(), "outside-generation")
	if err := os.Rename(generation, external); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, generation); err != nil {
		t.Fatal(err)
	}
	generationEntries := directoryEntries(t, filepath.Join(runtimeRoot, "generations"))
	validated, upCalls := runner.validated, len(runner.up)
	changed := baseConfig()
	changed.Storage.Bucket = "new-bucket"
	_, err = backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "resolve previous runtime generation") {
		t.Fatalf("error=%v", err)
	}
	if runner.storageCountCalls != 0 || runner.validated != 1 || len(runner.recreated) != 0 {
		t.Fatalf("side effects: count=%d validated=%d recreated=%v", runner.storageCountCalls, runner.validated, runner.recreated)
	}
	if runner.validated != validated || len(runner.up) != upCalls || !reflect.DeepEqual(directoryEntries(t, filepath.Join(runtimeRoot, "generations")), generationEntries) {
		t.Fatalf("candidate side effects: validated=%d up=%d generations=%v", runner.validated, len(runner.up), directoryEntries(t, filepath.Join(runtimeRoot, "generations")))
	}
	if got, readErr := os.Readlink(filepath.Join(runtimeRoot, "current")); readErr != nil || got != target {
		t.Fatalf("current link=%q err=%v, want unchanged target %q", got, readErr, target)
	}
}

func projectPathForTest(t *testing.T, root *projectfs.Root) string {
	t.Helper()
	path, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func directoryEntries(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		result = append(result, entry.Name())
	}
	return result
}

func TestReconcileAppliesProxyOnlyAfterHealthyRuntime(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	proxyClient := &recordingProxy{}
	backend := NewBackend(root, runner, &sequenceInspector{}, proxyClient)
	configuration := baseConfig()
	configuration.Network.StudioPort = 18002

	if _, err := backend.Reconcile(context.Background(), reconcileRequest(configuration, 0, 1)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got, want := proxyClient.applied, []proxy.Route{{Slug: "bee", Domain: "bee.example.com", APIPort: 18001, StudioPort: 18002, StudioEnabled: true, StudioUsername: "supabase", StudioPassword: "dashboard-password"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("proxy routes = %#v, want %#v", got, want)
	}
}

func TestRouteForProxyUsesPersistedManagedTLSPaths(t *testing.T) {
	configuration := baseConfig()
	configuration.Network.ManagedTLS = &contracts.ManagedTLSConfig{
		CertificateName: "cloudflare-origin",
		CertificateFile: "/etc/nginx/ssl/cloudflare-origin-example.pem",
		PrivateKeyFile:  "/etc/nginx/ssl/cloudflare-origin-example.key",
	}
	route, managed := routeForProxy("bee", configuration, contracts.ProjectSecrets{DashboardPassword: "dashboard-password"})
	if !managed {
		t.Fatal("route was not managed")
	}
	if route.CertificateFile != configuration.Network.ManagedTLS.CertificateFile || route.CertificateKeyFile != configuration.Network.ManagedTLS.PrivateKeyFile {
		t.Fatalf("TLS route = %#v", route)
	}
}

func TestAcceptanceInspectorFailureRestoresPreviousRuntimeAndRecreatesPriorAuth(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	inspector := &sequenceInspector{}
	backend := NewBackend(root, runner, inspector)
	first := reconcileRequest(baseConfig(), 0, 1)
	if _, err := backend.Reconcile(context.Background(), first); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	previous, _ := root.RuntimeComposePath("bee")
	previousBytes := string(mustReadRuntime(t, previous))
	inspector.reports = []health.Report{{Health: contracts.HealthUnhealthy}, {Health: contracts.HealthHealthy}}
	changed := baseConfig()
	changed.General.SiteURL = "https://broken.example.com"
	result, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil {
		t.Fatal("reconcile succeeded despite failed health check")
	}
	var failure *contracts.ReconcileFailure
	if !errors.As(err, &failure) || !failure.RollbackSucceeded {
		t.Fatalf("error = %v, want typed successful rollback", err)
	}
	if got := string(mustReadRuntime(t, previous)); got != previousBytes {
		t.Fatalf("runtime after rollback changed: %q", got)
	}
	if len(runner.removed) != 0 {
		t.Fatalf("removed services = %#v, want none", runner.removed)
	}
	if !containsString(runner.recreated, "auth") {
		t.Fatalf("recreated services = %#v, want prior Auth recreated during rollback", runner.recreated)
	}
	projectPath, _ := root.ProjectPath("bee")
	currentPointer := filepath.Join(projectPath, ".manager-runtime", "current")
	if target, readErr := os.Readlink(currentPointer); readErr != nil || !strings.HasPrefix(target, "generations/") {
		t.Fatalf("current runtime pointer = %q, err=%v; want restored generation", target, readErr)
	}
	if len(runner.recreated) != 8 {
		t.Fatalf("recreate calls = %#v, want candidate and rollback service sets", runner.recreated)
	}
	metadata, err := root.Metadata("bee")
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Revision != 1 {
		t.Fatalf("metadata revision = %d, want 1", metadata.Revision)
	}
	if !result.RolledBack {
		t.Fatal("failed reconcile did not report rollback success")
	}
}

func TestAcceptanceInspectorFailpointForcesCandidateRollback(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	backend.EnableAcceptanceInspectorFailure()
	changed := baseConfig()
	changed.General.SiteURL = "https://failpoint.example.com"
	changed.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"google": {Enabled: false}}
	result, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil {
		t.Fatal("failpoint reconcile unexpectedly succeeded")
	}
	var failure *contracts.ReconcileFailure
	if !errors.As(err, &failure) || !failure.RollbackSucceeded || !result.RolledBack {
		t.Fatalf("failpoint result=%#v failure=%v, want successful rollback", result, err)
	}
	metadata, err := root.Metadata("bee")
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Revision != 1 {
		t.Fatalf("metadata revision=%d, want 1 after failpoint rollback", metadata.Revision)
	}
	if len(runner.recreated) < 2 {
		t.Fatalf("inspector failpoint recreated services=%#v, want candidate and previous runtime", runner.recreated)
	}
}

func TestReconcileRenderFailureReportsRuntimeUnchangedForManagerRecovery(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	changed := baseConfig()
	changed.Database.Extensions = []string{"unsupported-extension"}
	result, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil {
		t.Fatal("render-invalid reconcile unexpectedly succeeded")
	}
	var failure *contracts.ReconcileFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v, want typed reconcile failure", err)
	}
	if failure.RuntimeChanged || result.RuntimeChanged {
		t.Fatalf("render failure reported runtime changed: failure=%v result=%#v", failure.RuntimeChanged, result)
	}
}

func TestReconcileValidatesStagedCandidateOnStableProjectDir(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(runner.validatedCompose, ".candidate-") {
		t.Fatalf("validated compose = %q, want staged candidate", runner.validatedCompose)
	}
	if !strings.HasSuffix(runner.validatedEnv, "/.env") || strings.Contains(runner.validatedEnv, ".manager-runtime/current") {
		t.Fatalf("validated env = %q, want candidate env", runner.validatedEnv)
	}
	project, _ := root.ProjectPath("bee")
	if runner.validatedDir != project {
		t.Fatalf("validated project dir = %q, want %q", runner.validatedDir, project)
	}
}

func TestRedactedReconcileDiagnosticUsesServerTerminologyWithoutCause(t *testing.T) {
	message := redactedReconcileDiagnostic(contracts.ReconcileProjectRequest{}, nil)
	if message != "Server runtime reconciliation failed" {
		t.Fatalf("redactedReconcileDiagnostic() = %q", message)
	}
}

func TestRedactedReconcileDiagnosticHidesResolvedOfficialTemplateTag(t *testing.T) {
	message := redactedReconcileDiagnostic(contracts.ReconcileProjectRequest{}, errors.New("resolve official Supabase template: read official Supabase template self-hosted/v0.8.0: context deadline exceeded"))
	if message != "Unable to retrieve the official Supabase runtime template. Check the server network connection and retry." {
		t.Fatalf("redactedReconcileDiagnostic() = %q", message)
	}
}

func TestRedactedReconcileDiagnosticReportsGitHubRateLimit(t *testing.T) {
	cause := fmt.Errorf("resolve official Supabase template: %w", &officialtemplate.RateLimitError{Reset: time.Date(2026, 9, 4, 1, 53, 34, 0, time.UTC)})
	message := redactedReconcileDiagnostic(contracts.ReconcileProjectRequest{}, cause)
	want := "GitHub API rate limit exceeded while retrieving the official Supabase runtime template. Retry after 2026-09-04T01:53:34Z."
	if message != want {
		t.Fatalf("redactedReconcileDiagnostic() = %q, want %q", message, want)
	}
}

func TestReconcilePollsStartingHealthBeforeAdvancingRevision(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	inspector := &sequenceInspector{reports: []health.Report{{Health: contracts.HealthStarting}, {Health: contracts.HealthHealthy}}}
	backend := NewBackend(root, runner, inspector)
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("reconcile with transient starting health: %v", err)
	}
	if inspector.calls < 2 {
		t.Fatalf("health calls = %d, want bounded polling", inspector.calls)
	}
}

func TestHealthFailureErrorNamesUnhealthyServices(t *testing.T) {
	err := healthFailureError(health.Report{
		Health: contracts.HealthUnhealthy,
		Services: []contracts.ServiceState{
			{Name: "db", Health: contracts.HealthHealthy, Status: "running"},
			{Name: "auth", Health: contracts.HealthUnhealthy, Status: "restarting"},
			{Name: "realtime", Health: contracts.HealthStarting, Status: "running"},
		},
	})
	message := err.Error()
	for _, want := range []string{"runtime health is UNHEALTHY", "auth (restarting, UNHEALTHY)", "realtime (running, STARTING)"} {
		if !strings.Contains(message, want) {
			t.Fatalf("healthFailureError() = %q, missing %q", message, want)
		}
	}
}

func TestInitialReconcileFailureRemovesRuntimeBeforeClearingGeneration(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	inspector := &sequenceInspector{reports: []health.Report{{Health: contracts.HealthUnhealthy}}}
	backend := NewBackend(root, runner, inspector)

	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err == nil {
		t.Fatal("initial reconcile unexpectedly succeeded")
	}
	if len(runner.down) != 1 {
		t.Fatalf("down calls = %d, want only this attempt's rollback", len(runner.down))
	}
	if len(runner.removed) != 0 {
		t.Fatalf("remove-stopped calls = %#v, want none for initial failure", runner.removed)
	}
}

func TestInitialReconcileFailureResetsDatabaseData(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{onUpDatabase: func() error {
		data := filepath.Join(project, "volumes", "db", "data")
		if err := os.MkdirAll(data, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(data, "PG_VERSION"), []byte("17"), 0o600)
	}}
	backend := NewBackend(root, runner, &sequenceInspector{reports: []health.Report{{Health: contracts.HealthUnhealthy}}})

	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err == nil {
		t.Fatal("initial reconcile unexpectedly succeeded")
	}
	if _, err := os.Lstat(filepath.Join(project, "volumes", "db", "data")); !os.IsNotExist(err) {
		t.Fatalf("initial database data remains after failed reconcile: %v", err)
	}
}

func TestInitialReconcileStartsDatabaseBeforeDependents(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	if !equalStrings(runner.calls, []string{"reserve-db-config", "db", "verify-bootstrap", "sync-db-roles", "selected"}) {
		t.Fatalf("runtime calls = %#v, want clean database configuration and start before dependents", runner.calls)
	}
}

func TestInitialRetryPreservesUnownedDatabaseBeforeBootstrap(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	templateSnapshot, err := fixtureTemplateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	_, commit, err := root.StageRuntimeFiles("bee", projectfs.RuntimeFiles{Compose: []byte("previous"), Env: []byte("previous"), FunctionsEnv: []byte("previous"), TemplateFiles: templateSnapshot.Files})
	if err != nil {
		t.Fatal(err)
	}
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	project, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	dataDirectory := filepath.Join(project, "volumes", "db", "data")
	if err := os.MkdirAll(dataDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDirectory, "PG_VERSION"), []byte("15"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err == nil {
		t.Fatal("retry adopted an existing runtime and PGDATA without ownership")
	}
	if len(runner.calls) != 0 || runner.validated != 0 {
		t.Fatalf("runtime touched before ownership check: %#v", runner)
	}
	if version, err := os.ReadFile(filepath.Join(dataDirectory, "PG_VERSION")); err != nil || string(version) != "15" {
		t.Fatalf("unowned PGDATA changed: %q, %v", version, err)
	}
	backups, err := filepath.Glob(filepath.Join(project, "volumes", "db", "data.failed-bootstrap-*"))
	if err != nil || len(backups) != 0 {
		t.Fatalf("database backups = %v, err=%v; want none", backups, err)
	}
}

func TestInitialReconcileRollsBackIncompleteDatabaseBootstrapBeforeStartingDependents(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{bootstrapError: errors.New("official PostgreSQL bootstrap is incomplete: schema:graphql_public owner=\"\" want \"supabase_admin\"")}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err == nil || !strings.Contains(errors.Unwrap(err).Error(), "official PostgreSQL bootstrap is incomplete") {
		t.Fatalf("initial reconcile error = %v, want bootstrap contract violation", err)
	}
	if !equalStrings(runner.calls, []string{"reserve-db-config", "db", "verify-bootstrap", "down", "release-db-config"}) {
		t.Fatalf("runtime calls = %#v, want rollback before dependent services", runner.calls)
	}
	if len(runner.up) != 0 {
		t.Fatalf("dependent services were started after an incomplete bootstrap: %#v", runner.up)
	}
	if _, err := os.Lstat(filepath.Join(project, "volumes", "db", "data")); !os.IsNotExist(err) {
		t.Fatalf("incomplete bootstrap data remains after rollback: %v", err)
	}
}

func TestHealthTimeoutErrorNamesServicesStillStarting(t *testing.T) {
	err := healthTimeoutError(health.Report{Services: []contracts.ServiceState{
		{Name: "auth", Health: contracts.HealthStarting, Status: "running"},
		{Name: "realtime", Health: contracts.HealthStarting, Status: "running"},
	}})
	message := err.Error()
	if !strings.Contains(message, "auth") || !strings.Contains(message, "realtime") || !strings.Contains(message, "running") {
		t.Fatalf("timeout error = %q, want pending service diagnostics", message)
	}
}

func TestAffectedServicesCoversRenderedTopologyAndRuntimeFields(t *testing.T) {
	before := baseConfig()
	cases := []struct {
		name   string
		change func(*contracts.ProjectConfiguration)
		want   []string
	}{
		{"realtime tuning", func(c *contracts.ProjectConfiguration) { c.Realtime.MaxConnections = 200; c.Services.Realtime = true }, []string{"realtime"}},
		{"direct db", func(c *contracts.ProjectConfiguration) {
			c.Services.DirectDB = true
		}, []string{"db"}},
		{"imgproxy storage", func(c *contracts.ProjectConfiguration) { c.Services.Imgproxy = true }, []string{"storage"}},
		{"gateway toggle", func(c *contracts.ProjectConfiguration) { c.Services.Gateway = false }, []string{"api-gw"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after := before
			tc.change(&after)
			if got := affectedServices(before, after); !equalStrings(got, tc.want) {
				t.Fatalf("affected = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestServicesToRecreateAlwaysRefreshesFunctionLogCollector(t *testing.T) {
	before, after := baseConfig(), baseConfig()
	before.Services.Functions, after.Services.Functions = true, true
	got := servicesToRecreate(before, after, []string{"db", "functions", "function-log-collector"}, false)
	if !equalStrings(got, []string{"function-log-collector"}) {
		t.Fatalf("servicesToRecreate() = %v", got)
	}
}

func TestReconcileRollbackRemovesServicesAddedByFailedCandidate(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	inspector := &sequenceInspector{}
	backend := NewBackend(root, runner, inspector)
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	inspector.reports = []health.Report{{Health: contracts.HealthUnhealthy}, {Health: contracts.HealthHealthy}}
	changed := baseConfig()
	changed.Services.Imgproxy = true
	result, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !result.RolledBack {
		t.Fatalf("result=%#v err=%v, want rollback", result, err)
	}
	if !containsString(runner.removed, "imgproxy") {
		t.Fatalf("removed=%#v, want newly added imgproxy cleanup", runner.removed)
	}
}

func TestReconcileValidationFailureDoesNotRecreatePreviousServices(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	runner.validateError = errors.New("invalid candidate")
	changed := baseConfig()
	changed.General.SiteURL = "https://validation-failure.example.com"
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2)); err == nil {
		t.Fatal("validation failure returned success")
	}
	if len(runner.recreated) != 0 {
		t.Fatalf("recreated=%#v, want no runtime mutation on validation failure", runner.recreated)
	}
}

func TestReconcileRemovesDisabledServicesUsingPreviousCurrentModel(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	changed := baseConfig()
	changed.Services.Storage = false
	changed.Services.Functions = false
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2)); err != nil {
		t.Fatal(err)
	}
	if !equalStrings(runner.removed, []string{"function-log-collector", "functions", "storage"}) {
		t.Fatalf("removed = %#v", runner.removed)
	}
	if strings.Contains(runner.removedCompose, ".candidate-") {
		t.Fatalf("disabled removal used candidate path: %q", runner.removedCompose)
	}
	if !strings.Contains(runner.removedCompose, string(filepath.Separator)+"generations"+string(filepath.Separator)) {
		t.Fatalf("disabled removal did not use immutable previous generation: %q", runner.removedCompose)
	}
}

func TestReconcileProductionRunnerUsesCandidateThenCurrentAndDbFirst(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	executor := &captureComposeExecutor{}
	backend := NewBackend(root, compose.NewRunner(executor), &sequenceInspector{})
	req := reconcileRequest(baseConfig(), 0, 1)
	req.Secrets.JWTSecret = strings.Repeat("jwt-secret", 4)
	if _, err := backend.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(executor.calls) < 3 {
		t.Fatalf("compose calls = %#v", executor.calls)
	}
	if !strings.Contains(strings.Join(executor.calls[0], " "), ".candidate-") {
		t.Fatalf("first compose call did not validate candidate: %#v", executor.calls[0])
	}
	db, dependent := -1, -1
	for i, call := range executor.calls {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, " up -d --wait db") {
			db = i
		}
		if strings.Contains(joined, " up -d --remove-orphans") {
			dependent = i
		}
	}
	if db < 0 || dependent < 0 || db > dependent {
		t.Fatalf("compose calls not db-first: %#v", executor.calls)
	}
}

func TestInitialRollbackRestoresPointerWhenCandidateCleanupFails(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{downError: errors.New("injected candidate cleanup failure")}
	backend := NewBackend(root, runner, &sequenceInspector{reports: []health.Report{{Health: contracts.HealthUnhealthy}}})
	result, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1))
	if err == nil || result.RolledBack {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	current, _ := root.RuntimeComposePath("bee")
	if _, statErr := os.Lstat(current); !os.IsNotExist(statErr) {
		t.Fatalf("candidate current survived cleanup failure: %v", statErr)
	}
}

func TestReconcilePollsRealInspectorTransientServiceState(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := &sequencedContainerSource{}
	backend := NewBackend(root, &fakeReconcileRunner{}, health.NewInspector(source))
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if source.calls < 2 {
		t.Fatalf("container source calls = %d, want polling", source.calls)
	}
}

func TestWaitHealthyClassifiesPersistentDockerProbeTimeout(t *testing.T) {
	backend := NewBackend(nil, nil, &sequenceInspector{persistentErr: fmt.Errorf("list server containers: call Docker API: %w", context.DeadlineExceeded)})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	err := backend.waitHealthy(ctx, "bee", []string{"db"})
	var unavailable *dockerControlPlaneUnavailableError
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "list server containers") {
		t.Fatalf("waitHealthy error = %v, want classified Docker control-plane timeout", err)
	}
}

func TestRealComposeParserValidatesRevisionZeroFunctionsCandidateWithoutCurrent(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseConfig()
	cfg.Revision = 1
	out, err := render.Project(fixtureRenderInput(t, render.Input{ProjectID: "project-1", Slug: "bee", APIPort: 18001, Configuration: cfg, Secrets: contracts.ProjectSecrets{DatabasePassword: "db-password", JWTSecret: "jwt-secret", AnonKey: "anon-key", ServiceRoleKey: "service-key", DashboardPassword: "dashboard-password", SecretKeyBase: "secret-key-base", VaultEncryptionKey: "vault-key"}, RuntimeSecrets: map[string]string{"storage.secretAccessKey": "storage-secret"}}))
	if err != nil {
		t.Fatal(err)
	}
	ref, restore, _, err := root.StageRuntimeFilesWithRef("bee", projectfs.RuntimeFiles{Compose: []byte(out.Compose), Env: []byte(out.Env), FunctionsEnv: []byte(out.FunctionsEnv)})
	if err != nil {
		t.Fatal(err)
	}
	if err := pointFunctionsEnvAtCandidate(ref, out.Compose); err != nil {
		t.Fatal(err)
	}
	if err := compose.NewRunner(compose.OSExecutor{}).Validate(context.Background(), compose.ProjectRef{Slug: "bee", Dir: ref.ProjectDir, ComposeFile: ref.ComposeFile, EnvFile: ref.EnvFile}); err != nil {
		t.Fatalf("real compose config validation: %v", err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileAcceptsCompleteConfigurationWithoutRevisionGuards(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	first := reconcileRequest(baseConfig(), 0, 1)
	if _, err := backend.Reconcile(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	for _, next := range []int64{1, 0} {
		request := reconcileRequest(baseConfig(), 1, next)
		request.IdempotencyKey += "-invalid"
		if _, err := backend.Reconcile(context.Background(), request); err != nil {
			t.Fatalf("complete configuration with next revision %d was rejected: %v", next, err)
		}
	}
	mismatch := reconcileRequest(baseConfig(), 1, 2)
	mismatch.Configuration.Revision = 1
	if _, err := backend.Reconcile(context.Background(), mismatch); err != nil {
		t.Fatalf("complete configuration with mismatched revision was rejected: %v", err)
	}
}

func TestReconcileAllowsRuntimeToCatchUpWhenManagerRevisionIsAhead(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}

	// The manager may have durable revisions that were admitted while the
	// runtime was unavailable. A full candidate configuration is self-contained,
	// so a runtime behind the expected revision can safely catch up in one pass.
	request := reconcileRequest(baseConfig(), 11, 12)
	// ExpectedRevision and NextRevision are absent from the HTTP wire.
	request.ExpectedRevision, request.NextRevision = 0, 0
	request.IdempotencyKey = "catch-up"
	if _, err := backend.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("runtime catch-up was rejected: %v", err)
	}
	metadata, err := root.Metadata("bee")
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Revision != 12 {
		t.Fatalf("metadata revision = %d, want 12", metadata.Revision)
	}
}

func TestReconcileAcceptsRuntimeAheadOfManagerCandidate(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 1, 2)); err != nil {
		t.Fatal(err)
	}

	request := reconcileRequest(baseConfig(), 1, 2)
	request.IdempotencyKey = "runtime-ahead"
	if _, err := backend.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("runtime-ahead canonical apply error = %v", err)
	}
}

func TestReconcileDoesNotRejectCanonicalApplyForRuntimeAheadMetadata(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := NewBackend(root, &fakeReconcileRunner{}, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 1, 2)); err != nil {
		t.Fatal(err)
	}
	request := reconcileRequest(baseConfig(), 1, 3)
	request.IdempotencyKey = "canonical-apply"
	if _, err := backend.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("canonical apply was rejected because metadata was ahead of client revision: %v", err)
	}
}

func TestReconcileFailureIsTypedCachedAndReplayedWithoutDocker(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	inspector := &sequenceInspector{}
	backend := NewBackend(root, runner, inspector)
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	inspector.reports = []health.Report{{Health: contracts.HealthUnhealthy}, {Health: contracts.HealthHealthy}}
	request := reconcileRequest(func() contracts.ProjectConfiguration {
		c := baseConfig()
		c.General.SiteURL = "https://failure.example.com"
		return c
	}(), 1, 2)
	before := runner.validated + len(runner.recreated) + len(runner.removed)
	result, err := backend.Reconcile(context.Background(), request)
	if err == nil || !result.RolledBack || result.Error == nil {
		t.Fatalf("first failure result=%#v err=%v", result, err)
	}
	if result.Error.Message != "Server runtime reconciliation failed" || !strings.Contains(result.Diagnostic, "runtime health is") || result.DiagnosticVersion != contracts.DiagnosticVersionCompleteRedaction {
		t.Fatalf("failure result = %#v, want canonical error plus versioned concrete diagnostic", result)
	}
	after := runner.validated + len(runner.recreated) + len(runner.removed)
	if _, replayErr := backend.Reconcile(context.Background(), request); replayErr == nil {
		t.Fatal("failure replay returned success")
	}
	if got := runner.validated + len(runner.recreated) + len(runner.removed); got != after || after <= before {
		t.Fatalf("replay performed Docker operations: before=%d after=%d now=%d", before, after, got)
	}
}

func TestReconcileReplayRedactsOriginalConfigurationSecretInput(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	const oldSecret = "cached-reconcile-config-secret"
	configuration := baseConfig()
	configuration.General.SiteURL = "https://cached-secret.example.com"
	configuration.General.StudioPassword = contracts.SecretInput{Value: oldSecret}
	request := reconcileRequest(configuration, 1, 2)
	runner.validateError = errors.New("compose validation failed with " + oldSecret)
	initial, err := backend.Reconcile(context.Background(), request)
	if err == nil || initial.Error == nil || strings.Contains(initial.Error.Message, oldSecret) {
		t.Fatalf("initial result/error leaked or succeeded: %#v %v", initial, err)
	}
	retry := request
	retry.Configuration = baseConfig()
	retry.RuntimeSecrets = nil
	replayed, err := backend.Reconcile(context.Background(), retry)
	var failure *contracts.ReconcileFailure
	if err == nil || !errors.As(err, &failure) || replayed.Error == nil || strings.Contains(replayed.Error.Message, oldSecret) || (failure.Response.Error != nil && strings.Contains(failure.Response.Error.Message, oldSecret)) || strings.Contains(err.Error(), oldSecret) {
		t.Fatalf("replay leaked or succeeded: result=%#v failure=%#v error=%v", replayed, failure, err)
	}
	if encoded, err := json.Marshal(replayed); err != nil || !strings.Contains(string(encoded), `"diagnosticVersion"`) {
		t.Fatalf("current replay diagnostic is not versioned: %s %v", encoded, err)
	}
}

func TestReconcileMetadataWriteFailureRestoresRuntimeBeforeReturning(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	composePath, _ := root.RuntimeComposePath("bee")
	before := string(mustReadRuntime(t, composePath))
	failMetadata := true
	root.SetMetadataWriteHookForTest(func(string, projectfs.Metadata) error {
		if failMetadata {
			return errors.New("injected metadata write failure")
		}
		return nil
	})
	changed := baseConfig()
	changed.General.SiteURL = "https://metadata-failure.example.com"
	result, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !result.RolledBack {
		t.Fatalf("result=%#v err=%v, want rollback", result, err)
	}
	if got := string(mustReadRuntime(t, composePath)); got != before {
		t.Fatalf("runtime after metadata failure = %q, want old", got)
	}
}

func TestReconcileMetadataWriteFailureRestoresPreviousManagedProxy(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	proxyClient := &recordingProxy{}
	backend := NewBackend(root, runner, &sequenceInspector{}, proxyClient)
	initial := baseConfig()
	initial.Network.StudioPort = 18002
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(initial, 0, 1)); err != nil {
		t.Fatal(err)
	}
	root.SetMetadataWriteHookForTest(func(string, projectfs.Metadata) error {
		return errors.New("injected metadata write failure")
	})
	changed := initial
	changed.General.Domain = "new.example.com"
	changed.General.SiteURL = "https://new.example.com"
	result, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || !result.RolledBack {
		t.Fatalf("result=%#v err=%v, want rollback", result, err)
	}
	want := []proxy.Route{
		{Slug: "bee", Domain: "bee.example.com", APIPort: 18001, StudioPort: 18002, StudioEnabled: true, StudioUsername: "supabase", StudioPassword: "dashboard-password"},
		{Slug: "bee", Domain: "new.example.com", APIPort: 18001, StudioPort: 18002, StudioEnabled: true, StudioUsername: "supabase", StudioPassword: "dashboard-password"},
		{Slug: "bee", Domain: "bee.example.com", APIPort: 18001, StudioPort: 18002, StudioEnabled: true, StudioUsername: "supabase", StudioPassword: "dashboard-password"},
	}
	if got := proxyClient.applied; !reflect.DeepEqual(got, want) {
		t.Fatalf("proxy routes = %#v, want %#v", got, want)
	}
}

func TestReconcileMetadataWriteAndRuntimeRollbackFailureReportsChanged(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	writes := 0
	root.SetMetadataWriteHookForTest(func(string, projectfs.Metadata) error {
		writes++
		if writes >= 1 {
			return errors.New("injected final metadata publication failure")
		}
		return nil
	})
	runner.recreateError = errors.New("injected runtime rollback failure")
	changed := baseConfig()
	changed.General.SiteURL = "https://dual-failure.example.com"
	result, err := backend.Reconcile(context.Background(), reconcileRequest(changed, 1, 2))
	if err == nil || result.RolledBack || !result.RuntimeChanged {
		t.Fatalf("result=%#v err=%v, want changed runtime with unknown rollback", result, err)
	}
}

type fakeReconcileRunner struct {
	pulled            int
	recreatedRuntime  int
	storageObjects    int64
	storageCountCalls int
	storageCountError error
	validated         int
	validatedDir      string
	validatedCompose  string
	validatedEnv      string
	up                [][]string
	recreated         []string
	removed           []string
	removedCompose    string
	removeError       error
	downError         error
	validateError     error
	recreateError     error
	down              []string
	calls             []string
	onUpDatabase      func() error
	bootstrapError    error
}

func (r *fakeReconcileRunner) Pull(context.Context, compose.ProjectRef) error {
	r.pulled++
	return nil
}

type recordingProxy struct {
	applied []proxy.Route
	removed []string
}

func (p *recordingProxy) Apply(_ context.Context, route proxy.Route) error {
	p.applied = append(p.applied, route)
	return nil
}

func (p *recordingProxy) Remove(_ context.Context, slug string) error {
	p.removed = append(p.removed, slug)
	return nil
}

type captureComposeExecutor struct {
	calls       [][]string
	volumeOwner string
}

func (e *captureComposeExecutor) Run(_ context.Context, _ string, args, _ []string) ([]byte, error) {
	e.calls = append(e.calls, append([]string(nil), args...))
	if len(args) >= 2 && args[0] == "volume" {
		switch args[1] {
		case "create":
			for _, arg := range args {
				if owner, ok := strings.CutPrefix(arg, "io.supabase-manager.bootstrap-owner="); ok {
					e.volumeOwner = owner
				}
			}
		case "inspect":
			if args[3] == "{{json .Labels}}" {
				return []byte(`{"com.docker.compose.project":"supabase-manager-bee","com.docker.compose.volume":"db-config","io.supabase-manager.project-id":"project-1"}`), nil
			}
			return []byte(e.volumeOwner), nil
		}
	}
	if strings.Contains(strings.Join(args, " "), "exec -T db psql") {
		if strings.Contains(args[len(args)-1], "pg_control_system") {
			return []byte("123"), nil
		}
		return []byte("schema:auth:supabase_admin\nschema:graphql_public:supabase_admin\nfunction:auth.email:supabase_auth_admin\nfunction:auth.role:supabase_auth_admin\nfunction:auth.uid:supabase_auth_admin\n"), nil
	}
	return nil, nil
}

func (e *captureComposeExecutor) RunInput(_ context.Context, _ string, args, _ []string, _ []byte) ([]byte, error) {
	e.calls = append(e.calls, append([]string(nil), args...))
	if args[len(args)-1] == "-" {
		return []byte("SBI_BOUND"), nil
	}
	return nil, nil
}

type sequencedContainerSource struct{ calls int }

func (s *sequencedContainerSource) Containers(context.Context, string) ([]health.Container, error) {
	s.calls++
	state, healthState := "restarting", "starting"
	if s.calls > 1 {
		state, healthState = "running", "healthy"
	}
	containers := make([]health.Container, 0, 8)
	for _, service := range []string{"api-gw", "auth", "auth-templates", "db", "function-log-collector", "functions", "meta", "rest", "storage", "studio"} {
		containers = append(containers, health.Container{Service: service, State: state, Health: healthState})
	}
	return containers, nil
}

func (r *fakeReconcileRunner) UpDatabase(context.Context, compose.ProjectRef) error {
	r.calls = append(r.calls, "db")
	if r.onUpDatabase != nil {
		return r.onUpDatabase()
	}
	return nil
}
func (r *fakeReconcileRunner) StorageObjectCount(context.Context, compose.ProjectRef) (int64, error) {
	r.storageCountCalls++
	return r.storageObjects, r.storageCountError
}
func (r *fakeReconcileRunner) VerifyDatabaseBootstrap(context.Context, compose.ProjectRef) error {
	r.calls = append(r.calls, "verify-bootstrap")
	return r.bootstrapError
}
func (r *fakeReconcileRunner) SynchronizeDatabaseRolePasswords(context.Context, compose.ProjectRef) error {
	r.calls = append(r.calls, "sync-db-roles")
	return nil
}
func (r *fakeReconcileRunner) DeleteDatabaseConfig(context.Context, compose.ProjectRef, string) error {
	r.calls = append(r.calls, "delete-db-config")
	return nil
}
func (r *fakeReconcileRunner) ReserveDatabaseConfig(context.Context, compose.ProjectRef, string) (func(context.Context) error, error) {
	r.calls = append(r.calls, "reserve-db-config")
	return func(context.Context) error {
		r.calls = append(r.calls, "release-db-config")
		return nil
	}, nil
}
func (r *fakeReconcileRunner) UpServices(_ context.Context, _ compose.ProjectRef, services ...string) error {
	r.up = append(r.up, append([]string(nil), services...))
	return nil
}
func (r *fakeReconcileRunner) Stop(context.Context, compose.ProjectRef) error { return nil }
func (r *fakeReconcileRunner) Restart(context.Context, compose.ProjectRef, ...string) error {
	return nil
}
func (r *fakeReconcileRunner) DownRuntime(_ context.Context, project compose.ProjectRef) error {
	r.down = append(r.down, project.ComposeFile)
	r.calls = append(r.calls, "down")
	return r.downError
}
func (r *fakeReconcileRunner) Validate(_ context.Context, project compose.ProjectRef) error {
	r.validated++
	r.validatedDir, r.validatedCompose, r.validatedEnv = project.Dir, project.ComposeFile, project.EnvFile
	return r.validateError
}
func (r *fakeReconcileRunner) UpSelected(_ context.Context, _ compose.ProjectRef, services ...string) error {
	r.calls = append(r.calls, "selected")
	r.up = append(r.up, append([]string(nil), services...))
	return nil
}
func (r *fakeReconcileRunner) Recreate(_ context.Context, _ compose.ProjectRef, services ...string) error {
	r.recreated = append(r.recreated, services...)
	return r.recreateError
}
func (r *fakeReconcileRunner) RecreateRuntime(context.Context, compose.ProjectRef) error {
	r.recreatedRuntime++
	return r.recreateError
}
func (r *fakeReconcileRunner) RemoveStopped(_ context.Context, project compose.ProjectRef, services ...string) error {
	r.removed = append(r.removed, services...)
	r.removedCompose = project.ComposeFile
	if r.removeError != nil {
		return r.removeError
	}
	return nil
}

type sequenceInspector struct {
	reports       []health.Report
	errors        []error
	persistentErr error
	calls         int
}

func (i *sequenceInspector) Project(context.Context, health.ProjectRef) (health.Report, error) {
	i.calls++
	if i.persistentErr != nil {
		return health.Report{}, i.persistentErr
	}
	if len(i.errors) > 0 {
		err := i.errors[0]
		i.errors = i.errors[1:]
		return health.Report{}, err
	}
	if len(i.reports) == 0 {
		return health.Report{Health: contracts.HealthHealthy}, nil
	}
	report := i.reports[0]
	i.reports = i.reports[1:]
	return report, nil
}

func baseConfig() contracts.ProjectConfiguration {
	return contracts.ProjectConfiguration{
		General:  contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://bee.example.com", SupabaseVersion: "self-hosted/v0.8.0"},
		Services: contracts.Services{Database: true, Gateway: true, Auth: true, REST: true, Studio: true, PostgresMeta: true, Storage: true, Functions: true},
		Auth:     contracts.AuthConfig{Enabled: true, Email: contracts.EmailAuthConfig{Enabled: true, AllowSignup: true}},
		Storage:  contracts.StorageConfig{Backend: contracts.StorageBackendLocal},
		Database: contracts.DatabaseConfig{Version: "17", MaxConnections: 100},
		Network:  contracts.NetworkConfig{Gateway: contracts.GatewayEnvoy, HTTPSMode: contracts.HTTPSModeExternal, APIPort: 18001},
	}
}

func reconcileRequest(config contracts.ProjectConfiguration, expected, next int64) contracts.ReconcileProjectRequest {
	config.Revision = next
	return contracts.ReconcileProjectRequest{OperationID: "op-" + strings.TrimSpace(config.General.SiteURL), IdempotencyKey: "key-" + strings.TrimSpace(config.General.SiteURL) + string(rune(next)), ProjectID: "project-1", ProjectName: "Bee", Slug: "bee", ExpectedRevision: expected, NextRevision: next, APIPort: 18001, Configuration: config, RuntimeSecrets: map[string]string{"storage.secretAccessKey": "storage-secret"}, Secrets: contracts.ProjectSecrets{DatabasePassword: "db-password", JWTSecret: "jwt-secret", AnonKey: "anon-key", ServiceRoleKey: "service-key", DashboardPassword: "dashboard-password", SecretKeyBase: "secret-key-base", VaultEncryptionKey: "vault-key"}}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
func mustReadRuntime(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestR2RegionCorrectionDoesNotChangeStorageLocation(t *testing.T) {
	before := contracts.StorageConfig{Backend: contracts.StorageBackendR2, Bucket: "usepulse", AccountID: "account", Region: "Asia-Pacific (APAC)"}
	after := before
	after.Region = "auto"
	if storageLocationChanged(before, after) {
		t.Fatal("correcting the R2 signing region must not require an empty bucket")
	}
	for _, field := range []string{"bucket", "account", "endpoint", "backend"} {
		changed := after
		switch field {
		case "bucket":
			changed.Bucket = "other"
		case "account":
			changed.AccountID = "other"
		case "endpoint":
			changed.Endpoint = "https://other.example.com"
		case "backend":
			changed.Backend = contracts.StorageBackendAWSS3
		}
		if !storageLocationChanged(before, changed) {
			t.Errorf("%s change must retain migration protection", field)
		}
	}
	for _, backend := range []contracts.StorageBackend{contracts.StorageBackendS3, contracts.StorageBackendAWSS3} {
		before.Backend = backend
		after.Backend = backend
		if !storageLocationChanged(before, after) {
			t.Errorf("%s region change must retain migration protection", backend)
		}
	}
}

func TestOfficialUpgradeWithWorkerLimitsAndRollback(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	inspector := &sequenceInspector{}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, inspector)
	cfg := baseConfig()
	apply := func(n int64, sync bool) error {
		req := reconcileRequest(cfg, n-1, n)
		req.ForceRecreate = sync
		_, err := backend.Reconcile(context.Background(), req)
		return err
	}
	if err := apply(1, false); err != nil {
		t.Fatal(err)
	}
	project, _ := root.ProjectPath("bee")
	const main = "volumes/functions/main/index.ts"
	const api = "volumes/api/envoy/envoy.yaml"
	const user = "volumes/functions/hello/index.ts"
	const db = "volumes/db/_supabase.sql"
	const added = "volumes/api/added.sh"
	const removed = "volumes/logs/vector.yml"
	read := func(name string) string { return string(mustReadRuntime(t, filepath.Join(project, name))) }
	write := func(name, value string) {
		path := filepath.Join(project, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	original, oldAPI, oldDB, oldVector := read(main), read(api), read(db), read(removed)
	write(user, "user function")
	const pooler = "volumes/pooler/pooler.exs"
	oldPooler := read(pooler)
	write(pooler, "local override")
	timeout, memory := 120000, 512
	cfg.Functions.WorkerTimeoutMs = &timeout
	cfg.Functions.MemoryLimitMb = &memory
	if err := apply(2, false); err != nil {
		t.Fatal(err)
	}
	configured := read(main)
	if !strings.Contains(configured, "const workerTimeoutMs = 120000") || !strings.Contains(configured, "const memoryLimitMb = 512") || !strings.Contains(configured, "isValidHybridJWT") {
		t.Fatal("worker overrides or upstream JWT logic missing")
	}
	if read(".manager-template/files/"+main) != original {
		t.Fatal("worker override contaminated snapshot")
	}
	snapshot, err := fixtureTemplateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Ref = "self-hosted/v9.0.0"
	snapshot.Files[main] = []byte("// new release\n" + original)
	snapshot.Files[api] = []byte("new gateway")
	snapshot.Files[user] = []byte("vendor demo")
	snapshot.Files[db] = []byte("new bootstrap")
	snapshot.Files["volumes/pooler/pooler.exs"] = []byte("new pooler")
	snapshot.Files[added] = []byte("#!/bin/sh")
	delete(snapshot.Files, removed)
	backend.templates = fixtureTemplateSource{snapshot}
	var failure *contracts.ReconcileFailure
	calls := len(runner.calls)
	if err := apply(30, true); !errors.As(err, &failure) || !strings.Contains(failure.Response.Diagnostic, "runtime file conflict: "+pooler) || failure.RuntimeChanged {
		t.Fatalf("missing actionable conflict: %+v", failure)
	}
	if len(runner.calls) != calls || read(pooler) != "local override" || read(main) != configured || read(".manager-template/files/"+main) != original {
		t.Fatal("conflict changed runtime")
	}
	write(pooler, oldPooler)
	inspector.reports = []health.Report{{Health: contracts.HealthUnhealthy}, {Health: contracts.HealthHealthy}}
	if err := apply(3, true); !errors.As(err, &failure) || !failure.RollbackSucceeded {
		t.Fatalf("rollback: %v", err)
	}
	if read(main) != configured || read(api) != oldAPI || read(db) != oldDB || read(user) != "user function" || read(removed) != oldVector || read(".manager-template/files/"+main) != original {
		t.Fatal("rollback did not restore files")
	}
	if _, err := os.Stat(filepath.Join(project, added)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("new file survived rollback")
	}
	if err := apply(4, true); err != nil {
		t.Fatal(err)
	}
	if read(main) != "// new release\n"+configured || read(api) != "new gateway" || read(db) != oldDB || read(user) != "user function" || read(pooler) != "new pooler" {
		t.Fatal("upgrade lost settings or user data")
	}
	cached, err := root.OfficialTemplateFiles("bee")
	if err != nil || !reflect.DeepEqual(cached, snapshot.Files) {
		t.Fatalf("wrong project snapshot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, removed)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("obsolete managed file retained")
	}
	cfg.Functions = contracts.FunctionsConfig{}
	if err := apply(5, false); err != nil {
		t.Fatal(err)
	}
	if read(main) != string(snapshot.Files[main]) {
		t.Fatal("failed to restore official defaults")
	}
	write(main, "operator code")
	cfg.Functions.MemoryLimitMb = &memory
	if err := apply(6, false); err == nil || read(main) != "operator code" {
		t.Fatal("custom main overwritten or ignored")
	}
}

func (*fakeReconcileRunner) EnsureBackupIdentity(context.Context, compose.ProjectRef, string, string, string) (string, error) {
	return "123", nil
}

type editAtHealthCheck struct {
	path   string
	edited bool
}

func (i *editAtHealthCheck) Project(context.Context, health.ProjectRef) (health.Report, error) {
	if !i.edited {
		i.edited = true
		if err := os.WriteFile(i.path, []byte("concurrent edit"), 0600); err != nil {
			return health.Report{}, err
		}
	}
	return health.Report{Health: contracts.HealthHealthy}, nil
}

func TestHealthyRuntimeWithChangedMountCannotPublish(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	cfg := baseConfig()
	if _, err := backend.Reconcile(t.Context(), reconcileRequest(cfg, 0, 1)); err != nil {
		t.Fatal(err)
	}
	dir, _ := root.ProjectPath("bee")
	const worker = "volumes/functions/main/index.ts"
	const api = "volumes/api/envoy/envoy.yaml"
	read := func(name string) string { return string(mustReadRuntime(t, filepath.Join(dir, name))) }
	original := read(worker)
	release, err := fixtureTemplateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	release.Files[worker] = []byte("// updated\n" + original)
	backend.templates = fixtureTemplateSource{release}
	backend.inspector = &editAtHealthCheck{path: filepath.Join(dir, api)}
	req := reconcileRequest(cfg, 1, 2)
	req.ForceRecreate = true
	_, err = backend.Reconcile(t.Context(), req)
	var failure *contracts.ReconcileFailure
	if !errors.As(err, &failure) || !failure.RollbackSucceeded || !strings.Contains(failure.Response.Diagnostic, "runtime file verification failed: "+api) {
		t.Fatalf("missing post-health failure: %+v", failure)
	}
	if runner.recreatedRuntime != 2 || read(api) != "concurrent edit" || read(worker) != original || read(".manager-template/files/"+worker) != original {
		t.Fatal("wrong rollback or external edit lost")
	}
}

func (*fakeReconcileRunner) OAuthMatches(context.Context, compose.ProjectRef, map[string]contracts.OAuthProviderConfig, map[string]string) (bool, error) {
	return true, nil
}

type driftRunner struct {
	*fakeReconcileRunner
	checks []bool
}

func (r *driftRunner) OAuthMatches(context.Context, compose.ProjectRef, map[string]contracts.OAuthProviderConfig, map[string]string) (bool, error) {
	if len(r.checks) == 0 {
		return false, errors.New("unexpected check")
	}
	ok := r.checks[0]
	r.checks = r.checks[1:]
	return ok, nil
}
func TestReconcileOAuthSecretOnly(t *testing.T) {
	for _, verified := range []bool{true, false} {
		root, err := projectfs.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		r := &driftRunner{&fakeReconcileRunner{}, []bool{true, false, verified}}
		b := NewBackend(root, r, &sequenceInspector{})
		cfg := baseConfig()
		cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"x": {Enabled: true, ClientID: "client", SecretSet: true}}
		first := reconcileRequest(cfg, 0, 1)
		first.RuntimeSecrets["oauth.x.secret"] = "old"
		if _, err = b.Reconcile(context.Background(), first); err != nil {
			t.Fatal(err)
		}
		next := reconcileRequest(cfg, 1, 2)
		next.RuntimeSecrets["oauth.x.secret"] = "new"
		result, err := b.Reconcile(context.Background(), next)
		if len(r.checks) != 0 || !contains(r.recreated, "auth") {
			t.Fatal("did not recreate and verify Auth")
		}
		if verified {
			if err != nil || !contains(result.RecreatedServices, "auth") {
				t.Fatal("not applied", err)
			}
		} else {
			var failure *contracts.ReconcileFailure
			if !errors.As(err, &failure) || !failure.RollbackSucceeded || !strings.Contains(failure.Cause.Error(), "OAuth") || strings.Count(strings.Join(r.recreated, ","), "auth") != 2 {
				t.Fatal("not rolled back", err)
			}
		}
	}
}
