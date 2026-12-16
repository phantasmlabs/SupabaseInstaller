package functions

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestQueueAndRunDeployPersistsOperationWithoutArchiveInDatabase(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	p := contracts.Project{ID: "p-1", Name: "Bee", Slug: "bee", Status: contracts.ProjectStatusRunning, Health: contracts.HealthHealthy, Services: contracts.Services{Functions: true}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: "bee.example.com"}, Services: p.Services}); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(database, func() string { return "op-1" }, time.Now)
	spool, err := NewSpool(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	client := &serviceProvisionerFake{}
	service := NewService(database, ops, spool, client, time.Now)
	queued, err := service.QueueDeploy(context.Background(), p, "demo", bytes.NewBufferString("zip"))
	if err != nil {
		t.Fatal(err)
	}
	if queued.Status != operation.Queued {
		t.Fatalf("queued status = %s", queued.Status)
	}
	if _, err := service.Run(context.Background(), p, queued); err != nil {
		t.Fatal(err)
	}
	completed, err := ops.Get(context.Background(), queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if completed.Status != operation.Succeeded || client.name != "demo" {
		t.Fatalf("operation/client = %#v/%q", completed, client.name)
	}
	if _, err := spool.Open(queued.ID); err == nil {
		t.Fatal("archive spool remains after terminal operation")
	}
}

func TestRunPersistsClientErrorUnchanged(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	p := contracts.Project{ID: "p-1", Name: "Bee", Slug: "bee", Status: contracts.ProjectStatusRunning, Health: contracts.HealthHealthy, Services: contracts.Services{Functions: true}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: "bee.example.com"}, Services: p.Services}); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(database, func() string { return "op-1" }, time.Now)
	spool, err := NewSpool(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	clientErr := &provisioner.ClientError{Code: "FUNCTION_DEPLOY_FAILED", Message: "function archive requires root index.ts", Status: 422}
	service := NewService(database, ops, spool, &serviceProvisionerFake{err: clientErr}, time.Now)
	queued, err := service.QueueDeploy(context.Background(), p, "demo", bytes.NewBufferString("zip"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Run(context.Background(), p, queued)
	if !errors.Is(err, clientErr) {
		t.Fatalf("Run() error = %v, want ClientError", err)
	}
	stored, err := ops.Get(context.Background(), queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ErrorMessage != clientErr.Error() {
		t.Fatalf("stored error = %q, want %q", stored.ErrorMessage, clientErr.Error())
	}
}

func TestFunctionLogsRemainAvailableWhenFunctionsDisabled(t *testing.T) {
	fake := &serviceProvisionerFake{logs: contracts.FunctionLogPage{Logs: []contracts.FunctionLogRecord{{ID: "old"}}}}
	service, p := functionLogsTestService(t, fake)
	page, err := service.FunctionLogs(context.Background(), p, "demo", contracts.FunctionLogQuery{Limit: 10})
	if err != nil || len(page.Logs) != 1 || page.Health.Status != "disabled" || fake.name != "demo" {
		t.Fatalf("page/error/name = %#v/%v/%q", page, err, fake.name)
	}
}

func TestFunctionLogsDisabledStillReturnsProvisionerFailure(t *testing.T) {
	want := errors.New("storage unavailable")
	service, p := functionLogsTestService(t, &serviceProvisionerFake{err: want})
	_, err := service.FunctionLogs(context.Background(), p, "demo", contracts.FunctionLogQuery{Limit: 10})
	if !errors.Is(err, want) {
		t.Fatalf("error=%v", err)
	}
}

func functionLogsTestService(t *testing.T, client Provisioner) (*Service, contracts.Project) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	p := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee", Services: contracts.Services{Functions: false}}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{Services: p.Services}); err != nil {
		t.Fatal(err)
	}
	return NewService(database, nil, nil, client, time.Now), p
}

type serviceProvisionerFake struct {
	name string
	err  error
	logs contracts.FunctionLogPage
}

func (f *serviceProvisionerFake) DeployFunction(_ context.Context, _ string, name, _ string, _ io.Reader) (contracts.FunctionDeploymentResult, error) {
	f.name = name
	return contracts.FunctionDeploymentResult{}, f.err
}
func (f *serviceProvisionerFake) ListFunctions(context.Context, string) ([]contracts.FunctionSummary, error) {
	return nil, nil
}
func (f *serviceProvisionerFake) FunctionLogs(_ context.Context, _ string, name string, _ contracts.FunctionLogQuery) (contracts.FunctionLogPage, error) {
	f.name = name
	return f.logs, f.err
}
func (*serviceProvisionerFake) ClearFunctionLogs(context.Context, string) (contracts.FunctionLogCleanupResult, error) {
	return contracts.FunctionLogCleanupResult{}, nil
}
func (*serviceProvisionerFake) CleanWorkspace(context.Context, string, contracts.WorkspaceCleanupOptions) (contracts.WorkspaceCleanupResult, error) {
	return contracts.WorkspaceCleanupResult{}, nil
}
func (f *serviceProvisionerFake) RollbackFunction(context.Context, string, string, string) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, f.err
}
func (f *serviceProvisionerFake) DeleteFunction(context.Context, string, string, string) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, f.err
}
