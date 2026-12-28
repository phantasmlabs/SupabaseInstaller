package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/proxy"
	"supabase-manager/internal/contracts"
)

func TestStartRunsDatabaseBeforeDependentServices(t *testing.T) {
	runner := &recordingRunner{}
	root, _ := projectfs.New(t.TempDir())
	backend := NewBackend(root, runner, staticInspector{})

	err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{Slug: "bee", Action: contracts.LifecycleStart})
	if err != nil {
		t.Fatalf("Lifecycle() error = %v", err)
	}
	if strings.Join(runner.calls, ",") != "db,verify-bootstrap,sync-db-roles,services:auth|auth-templates|rest|meta|studio|api-gw" {
		t.Fatalf("lifecycle calls = %#v", runner.calls)
	}
}

func TestLifecycleStartPreservesComposeRunnerOutput(t *testing.T) {
	runner := &recordingRunner{upDatabaseErr: errors.New("compose up db: exit status 1; output=database port is already allocated")}
	root, _ := projectfs.New(t.TempDir())
	backend := NewBackend(root, runner, staticInspector{})

	err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{Slug: "bee", Action: contracts.LifecycleStart})
	if err == nil || !strings.Contains(err.Error(), "output=database port is already allocated") {
		t.Fatalf("Lifecycle() error = %v, want Compose runner output", err)
	}
}

func TestRestartEnsuresAuthTemplatesIsRunning(t *testing.T) {
	runner := &recordingRunner{}
	root, _ := projectfs.New(t.TempDir())
	backend := NewBackend(root, runner, staticInspector{})

	if err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{Slug: "bee", Action: contracts.LifecycleRestart}); err != nil {
		t.Fatalf("Lifecycle() error = %v", err)
	}
	if strings.Join(runner.calls, ",") != "restart,services:auth-templates" {
		t.Fatalf("lifecycle calls = %#v", runner.calls)
	}
}

func TestDeleteDataIsRejectedWithoutManagerConfirmedPath(t *testing.T) {
	root, _ := projectfs.New(t.TempDir())
	_, _ = root.UpdateMetadata("bee", func(metadata *projectfs.Metadata) error { metadata.ProjectName = "Bee"; return nil })
	backend := NewBackend(root, &recordingRunner{}, staticInspector{})
	err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{Slug: "bee", Action: contracts.LifecycleDeleteData, ConfirmProjectName: "bee"})
	if err == nil || !strings.Contains(err.Error(), "exact server name") {
		t.Fatalf("Lifecycle() error = %v, want destructive-operation rejection", err)
	}
}

func TestDeleteDataUsesServerTerminologyWhenMetadataAndNameAreMissing(t *testing.T) {
	root, _ := projectfs.New(t.TempDir())
	backend := NewBackend(root, &recordingRunner{}, staticInspector{})
	err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{Slug: "bee", Action: contracts.LifecycleDeleteData})
	if err == nil || !strings.Contains(err.Error(), "server metadata is missing") {
		t.Fatalf("Lifecycle() error = %v, want server terminology", err)
	}
}

func TestOnlyConfirmedInstalledProjectReleasesDatabaseConfiguration(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := root.UpdateMetadata("bee", func(m *projectfs.Metadata) error {
		m.ProjectID, m.ProjectName, m.Revision = "p", "Bee", 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{}
	backend := NewBackend(root, runner, staticInspector{})
	request := contracts.LifecycleRequest{Action: contracts.LifecycleDeleteData, Slug: "bee", ProjectID: "other", ProjectName: "Bee", ConfirmProjectName: "Bee"}
	if err := backend.Lifecycle(t.Context(), request); err == nil {
		t.Fatal("accepted mismatched project identity")
	}
	request.ProjectID = "p"
	request.Action = contracts.LifecycleDeleteRuntime
	if err := backend.Lifecycle(t.Context(), request); err != nil || len(runner.calls) != 0 {
		t.Fatalf("runtime removal affected configuration: %v", err)
	}
	request.Action = contracts.LifecycleDeleteData
	if err := backend.Lifecycle(t.Context(), request); err != nil || !reflect.DeepEqual(runner.calls, []string{"delete-db-config"}) {
		t.Fatalf("delete data: %v, calls %v", err, runner.calls)
	}
}

func TestDeleteDataRemovesOnlyConfirmedContainedProject(t *testing.T) {
	base := t.TempDir()
	root, _ := projectfs.New(base)
	_, _ = root.UpdateMetadata("bee", func(metadata *projectfs.Metadata) error { metadata.ProjectName = "Bee"; return nil })
	if err := os.WriteFile(filepath.Join(base, "bee", "data.marker"), []byte("data"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	proxyClient := &recordingLifecycleProxy{}
	backend := NewBackend(root, &recordingRunner{}, staticInspector{}, proxyClient)

	err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{Slug: "bee", Action: contracts.LifecycleDeleteData, ConfirmProjectName: "Bee"})
	if err != nil {
		t.Fatalf("Lifecycle() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "bee")); !os.IsNotExist(err) {
		t.Fatalf("project directory still exists or stat failed: %v", err)
	}
	if _, err := os.Stat(base); err != nil {
		t.Fatalf("project root was removed: %v", err)
	}
	if got, want := proxyClient.removed, []string{"bee"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("removed proxy sites = %#v, want %#v", got, want)
	}
}

func TestDeleteDataUsesManagerProjectNameWhenMetadataNameIsMissing(t *testing.T) {
	base := t.TempDir()
	root, _ := projectfs.New(base)
	if _, err := root.UpdateMetadata("bee", func(metadata *projectfs.Metadata) error {
		metadata.ProjectID = "project-1"
		metadata.ProjectName = ""
		return nil
	}); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "bee", "data.marker"), []byte("data"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	backend := NewBackend(root, &recordingRunner{}, staticInspector{})
	err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{
		ProjectID: "project-1", ProjectName: "Bee", Slug: "bee", Action: contracts.LifecycleDeleteData, ConfirmProjectName: "Bee",
	})
	if err != nil {
		t.Fatalf("Lifecycle() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "bee")); !os.IsNotExist(err) {
		t.Fatalf("project directory still exists or stat failed: %v", err)
	}
}

func TestDeleteDataAllowsMissingProvisionerMetadataAfterManagerConfirmation(t *testing.T) {
	base := t.TempDir()
	root, _ := projectfs.New(base)
	if err := os.MkdirAll(filepath.Join(base, "bee", "runtime-data"), 0o700); err != nil {
		t.Fatalf("create project data: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "bee", "runtime-data", "marker"), []byte("data"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	backend := NewBackend(root, &recordingRunner{}, staticInspector{})
	err := backend.Lifecycle(context.Background(), contracts.LifecycleRequest{
		ProjectID: "project-1", ProjectName: "Bee", Slug: "bee", Action: contracts.LifecycleDeleteData, ConfirmProjectName: "Bee",
	})
	if err != nil {
		t.Fatalf("Lifecycle() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "bee")); !os.IsNotExist(err) {
		t.Fatalf("project directory still exists or stat failed: %v", err)
	}
}

type recordingRunner struct {
	calls         []string
	upDatabaseErr error
}

type recordingLifecycleProxy struct{ removed []string }

func (*recordingLifecycleProxy) Apply(context.Context, proxy.Route) error { return nil }
func (p *recordingLifecycleProxy) Remove(_ context.Context, slug string) error {
	p.removed = append(p.removed, slug)
	return nil
}

func (runner *recordingRunner) Pull(context.Context, compose.ProjectRef) error { return nil }

func (runner *recordingRunner) UpDatabase(context.Context, compose.ProjectRef) error {
	runner.calls = append(runner.calls, "db")
	return runner.upDatabaseErr
}
func (runner *recordingRunner) StorageObjectCount(context.Context, compose.ProjectRef) (int64, error) {
	return 0, nil
}
func (runner *recordingRunner) VerifyDatabaseBootstrap(context.Context, compose.ProjectRef) error {
	runner.calls = append(runner.calls, "verify-bootstrap")
	return nil
}
func (runner *recordingRunner) SynchronizeDatabaseRolePasswords(context.Context, compose.ProjectRef) error {
	runner.calls = append(runner.calls, "sync-db-roles")
	return nil
}
func (runner *recordingRunner) ReserveDatabaseConfig(context.Context, compose.ProjectRef, string) (func(context.Context) error, error) {
	return func(context.Context) error { return nil }, nil
}
func (runner *recordingRunner) DeleteDatabaseConfig(context.Context, compose.ProjectRef, string) error {
	runner.calls = append(runner.calls, "delete-db-config")
	return nil
}
func (runner *recordingRunner) UpServices(_ context.Context, _ compose.ProjectRef, services ...string) error {
	runner.calls = append(runner.calls, "services:"+strings.Join(services, "|"))
	return nil
}
func (runner *recordingRunner) Stop(context.Context, compose.ProjectRef) error { return nil }
func (runner *recordingRunner) Restart(context.Context, compose.ProjectRef, ...string) error {
	runner.calls = append(runner.calls, "restart")
	return nil
}
func (runner *recordingRunner) DownRuntime(context.Context, compose.ProjectRef) error { return nil }
func (runner *recordingRunner) Validate(context.Context, compose.ProjectRef) error    { return nil }
func (runner *recordingRunner) UpSelected(_ context.Context, _ compose.ProjectRef, services ...string) error {
	runner.calls = append(runner.calls, "selected:"+strings.Join(services, "|"))
	return nil
}
func (runner *recordingRunner) Recreate(_ context.Context, _ compose.ProjectRef, services ...string) error {
	runner.calls = append(runner.calls, "recreate:"+strings.Join(services, "|"))
	return nil
}
func (runner *recordingRunner) RecreateRuntime(context.Context, compose.ProjectRef) error {
	runner.calls = append(runner.calls, "recreate-runtime")
	return nil
}
func (runner *recordingRunner) RemoveStopped(_ context.Context, _ compose.ProjectRef, services ...string) error {
	runner.calls = append(runner.calls, "remove:"+strings.Join(services, "|"))
	return nil
}

type staticInspector struct{}

func (staticInspector) Project(context.Context, health.ProjectRef) (health.Report, error) {
	return health.Report{Health: contracts.HealthHealthy}, nil
}

func (*recordingRunner) EnsureBackupIdentity(context.Context, compose.ProjectRef, string, string, string) (string, error) {
	return "123", nil
}

func (*recordingRunner) OAuthMatches(context.Context, compose.ProjectRef, map[string]contracts.OAuthProviderConfig, map[string]string) (bool, error) {
	return true, nil
}
