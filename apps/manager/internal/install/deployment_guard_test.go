package install

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestHAInstallGuardsUsePersistedMode(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	stored := contracts.Project{ID: "ha-install", Name: "HA", Slug: "ha", Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: contracts.LocalNodeID, Generation: 2}}
	if err := database.CreateProject(context.Background(), stored, contracts.ProjectConfiguration{}); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(database, func() string { return "install-op" }, time.Now)
	provisioner := &fakeProvisioner{}
	o := NewOrchestrator(database, ops, nil, nil, provisioner, nil, time.Now)

	if _, err := o.CreateOperation(context.Background(), stored.ID); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("CreateOperation() error = %v", err)
	}
	queued, err := ops.Create(context.Background(), stored.ID, operation.TypeCreate)
	if err != nil {
		t.Fatal(err)
	}
	stale := stored
	stale.Deployment = contracts.LocalDeployment()
	if _, err := o.Run(context.Background(), stale, queued); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("Run() error = %v", err)
	}
	got, err := ops.Get(context.Background(), queued.ID)
	if err != nil || got.Status != operation.Failed {
		t.Fatalf("operation=%#v err=%v", got, err)
	}
	if provisioner.reconcile.ProjectID != "" || provisioner.runtimeRemoved || provisioner.dataRemoved {
		t.Fatalf("provisioner received work: %#v", provisioner)
	}
}
