package lifecycle

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestHARejectsLifecycleAdmissionBeforeProvisionerCall(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	p := contracts.Project{ID: "ha", Name: "HA", Slug: "ha", Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: contracts.LocalNodeID, Generation: 1}}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeProvisioner{}
	svc := NewService(database, operation.NewService(database, func() string { return "op-ha" }, time.Now), fake)
	if _, err := svc.Queue(context.Background(), p, ActionStart, ""); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("Queue() error = %v", err)
	}
	if fake.lastAction != "" {
		t.Fatalf("provisioner called with %q", fake.lastAction)
	}
	if active, found, err := database.FindActiveOperation(context.Background(), p.ID, operation.TypeStart); err != nil || found {
		t.Fatalf("active=%#v found=%v err=%v", active, found, err)
	}
}

func TestHARunTerminalizesQueuedOperationWithoutProvisionerCall(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	p := contracts.Project{ID: "ha-run", Name: "HA", Slug: "ha", Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: contracts.LocalNodeID, Generation: 2}}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{}); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(database, func() string { return "queued-before-mode-change" }, time.Now)
	queued, err := ops.Create(context.Background(), p.ID, operation.TypeStart)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeProvisioner{}
	_, err = NewService(database, ops, fake).Run(context.Background(), p, ActionStart, queued)
	if !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("Run() error = %v", err)
	}
	stored, getErr := ops.Get(context.Background(), queued.ID)
	if getErr != nil || stored.Status != operation.Failed {
		t.Fatalf("stored=%#v err=%v", stored, getErr)
	}
	if fake.lastAction != "" {
		t.Fatalf("provisioner called with %q", fake.lastAction)
	}
}

func TestStopCompletesOperationAndMarksProjectStopped(t *testing.T) {
	service, database, provisioner := newLifecycleService(t)
	project, _ := database.GetProject(context.Background(), "bee")
	queued, err := service.Queue(context.Background(), project, ActionStop, "")
	if err != nil {
		t.Fatalf("Queue() error = %v", err)
	}
	result, err := service.Run(context.Background(), project, ActionStop, queued)
	if err != nil || result.Status != operation.Succeeded || provisioner.lastAction != contracts.LifecycleStop {
		t.Fatalf("Run() = %#v, %v, action=%s", result, err, provisioner.lastAction)
	}
	updated, _ := database.GetProject(context.Background(), "bee")
	if updated.Status != contracts.ProjectStatusStopped || updated.Health != contracts.HealthStopped {
		t.Fatalf("project status = %s/%s", updated.Status, updated.Health)
	}
}

func TestDeleteDataRequiresExactProjectName(t *testing.T) {
	service, database, provisioner := newLifecycleService(t)
	project, _ := database.GetProject(context.Background(), "bee")
	_, err := service.Queue(context.Background(), project, ActionDeleteData, "bee")
	if err == nil {
		t.Fatal("Queue() accepted wrong-case project name")
	}
	if !strings.Contains(err.Error(), "exact server name confirmation is required") {
		t.Fatalf("Queue() error = %q, want server terminology", err)
	}
	if provisioner.lastAction != "" {
		t.Fatalf("Provisioner action = %s, want none", provisioner.lastAction)
	}
}

func TestRuntimeDeletionPreservesProjectAndDeployment(t *testing.T) {
	service, database, provisioner := newLifecycleService(t)
	project, err := database.GetProject(t.Context(), "bee")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ForceDelete(t.Context(), project, ActionDeleteRuntime, ""); err != nil {
		t.Fatal(err)
	}
	kept, err := database.GetProject(t.Context(), project.ID)
	if err != nil || kept.Status != contracts.ProjectStatusStopped || kept.Deployment != contracts.LocalDeployment() ||
		kept.Name != project.Name || kept.Slug != project.Slug || provisioner.lastAction != contracts.LifecycleDeleteRuntime {
		t.Fatalf("runtime removal lost project or targeted data: %+v, %v", kept, err)
	}
}

func TestForceDeleteRequiresExactServerName(t *testing.T) {
	service, database, _ := newLifecycleService(t)
	project, _ := database.GetProject(context.Background(), "bee")
	err := service.ForceDelete(context.Background(), project, ActionDeleteData, "bee")
	if err == nil || !strings.Contains(err.Error(), "exact server name confirmation is required") {
		t.Fatalf("ForceDelete() error = %v, want server terminology", err)
	}
}

func TestForceDeleteRemovesProjectMetadataOnlyAfterProvisionerSucceeds(t *testing.T) {
	service, database, provisioner := newLifecycleService(t)
	project, _ := database.GetProject(context.Background(), "bee")
	if err := service.ForceDelete(context.Background(), project, ActionDeleteData, "Bee"); err != nil {
		t.Fatalf("ForceDelete() error = %v", err)
	}
	if provisioner.lastAction != contracts.LifecycleDeleteData {
		t.Fatalf("provisioner action = %s, want delete data", provisioner.lastAction)
	}
	if provisioner.lastProjectName != "Bee" || provisioner.lastConfirmation != "Bee" {
		t.Fatalf("provisioner delete identity = %q/%q, want Bee/Bee", provisioner.lastProjectName, provisioner.lastConfirmation)
	}
	if _, err := database.GetProject(context.Background(), project.ID); err != store.ErrNotFound {
		t.Fatalf("project lookup error = %v, want metadata deleted", err)
	}
}

func TestForceDeleteLeavesMetadataWhenProvisionerFails(t *testing.T) {
	service, database, provisioner := newLifecycleService(t)
	project, _ := database.GetProject(context.Background(), "bee")
	provisioner.err = errors.New("runtime removal failed")
	if err := service.ForceDelete(context.Background(), project, ActionDeleteData, "Bee"); err == nil {
		t.Fatal("ForceDelete() succeeded despite provisioner failure")
	}
	if _, err := database.GetProject(context.Background(), project.ID); err != nil {
		t.Fatalf("project metadata was not preserved: %v", err)
	}
}

func TestRunPersistsClientErrorUnchanged(t *testing.T) {
	service, database, fake := newLifecycleService(t)
	project, _ := database.GetProject(context.Background(), "bee")
	queued, err := service.Queue(context.Background(), project, ActionStop, "")
	if err != nil {
		t.Fatal(err)
	}
	clientErr := &provisioner.ClientError{Code: "LIFECYCLE_FAILED", Message: "compose action failed: api-gw exited", Status: 422}
	fake.err = clientErr
	_, err = service.Run(context.Background(), project, ActionStop, queued)
	if !errors.Is(err, clientErr) {
		t.Fatalf("Run() error = %v, want ClientError", err)
	}
	stored, err := service.operations.Get(context.Background(), queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ErrorMessage != clientErr.Error() {
		t.Fatalf("stored error = %q, want %q", stored.ErrorMessage, clientErr.Error())
	}
}

type fakeProvisioner struct {
	lastAction       contracts.LifecycleAction
	lastProjectName  string
	lastConfirmation string
	err              error
}

func (fake *fakeProvisioner) Lifecycle(_ context.Context, request contracts.LifecycleRequest) error {
	fake.lastAction = request.Action
	fake.lastProjectName = request.ProjectName
	fake.lastConfirmation = request.ConfirmProjectName
	return fake.err
}
func (fake *fakeProvisioner) Inspect(_ context.Context, request contracts.InspectProjectRequest) (contracts.InspectProjectResponse, error) {
	return contracts.InspectProjectResponse{ProjectID: request.ProjectID, Health: contracts.HealthHealthy}, nil
}

func newLifecycleService(t *testing.T) (*Service, *store.Store, *fakeProvisioner) {
	t.Helper()
	database, _ := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	t.Cleanup(func() { _ = database.Close() })
	project := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Domain: "bee.example.com", SiteURL: "https://example.com", Status: contracts.ProjectStatusRunning, Health: contracts.HealthHealthy, SupabaseVersion: "self-hosted/v0.8.0", Preset: contracts.PresetLightweight, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	_ = database.CreateProject(context.Background(), project, contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: project.Domain, SiteURL: project.SiteURL, SupabaseVersion: project.SupabaseVersion}, Services: project.Services})
	operations := operation.NewService(database, func() string { return "op-1" }, time.Now)
	provisioner := &fakeProvisioner{}
	return NewService(database, operations, provisioner), database, provisioner
}
