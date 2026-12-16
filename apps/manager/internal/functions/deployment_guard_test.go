package functions

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type readCounter struct {
	reads  int
	source io.Reader
}

func (r *readCounter) Read(p []byte) (int, error) { r.reads++; return r.source.Read(p) }

func TestHAFunctionAdmissionDoesNotReadOrSpoolArchive(t *testing.T) {
	service, _, _, project, directory := newHAFunctionsGuardFixture(t)
	archive := &readCounter{source: bytes.NewBufferString("archive")}
	stale := project
	stale.Deployment = contracts.LocalDeployment()
	if _, err := service.QueueDeploy(context.Background(), stale, "demo", archive); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("QueueDeploy() error = %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if archive.reads != 0 || len(entries) != 0 {
		t.Fatalf("archive reads=%d spool entries=%d", archive.reads, len(entries))
	}
}

func TestHAFunctionRunAndResumeTerminalizeWithoutProvisionerOrLookup(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "run", true: "resume"}[resume], func(t *testing.T) {
			service, operations, spool, project, _ := newHAFunctionsGuardFixture(t)
			queued, err := operations.Create(context.Background(), project.ID, operation.Type(contracts.OperationDeployFunction))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := spool.Store(queued.ID, bytes.NewBufferString("archive")); err != nil {
				t.Fatal(err)
			}
			stale := project
			stale.Deployment = contracts.LocalDeployment()
			lookups := 0
			if resume {
				if err := service.Resume(context.Background(), func(context.Context, string) (contracts.Project, error) { lookups++; return stale, nil }); err != nil {
					t.Fatal(err)
				}
			} else if _, err := service.Run(context.Background(), stale, queued); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
				t.Fatalf("Run() error = %v", err)
			}
			got, err := operations.Get(context.Background(), queued.ID)
			if err != nil || got.Status != operation.Failed {
				t.Fatalf("operation=%#v err=%v", got, err)
			}
			fake := service.provisioner.(*serviceProvisionerFake)
			if fake.name != "" || lookups != 0 {
				t.Fatalf("provisioner name=%q lookups=%d", fake.name, lookups)
			}
			if file, err := spool.Open(queued.ID); err == nil {
				_ = file.Close()
				t.Fatal("operation spool was not cleaned")
			}
		})
	}
}

func TestCancelledFunctionRunPreservesQueuedOperationAndArchive(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	p := contracts.Project{ID: "cancelled-functions", Name: "Cancelled", Slug: "cancelled", Services: contracts.Services{Functions: true}}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{Services: p.Services}); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(database, func() string { return "cancelled-op" }, time.Now)
	queued, err := ops.Create(context.Background(), p.ID, operation.Type(contracts.OperationDeployFunction))
	if err != nil {
		t.Fatal(err)
	}
	spool, err := NewSpool(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := spool.Store(queued.ID, bytes.NewBufferString("archive")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewService(database, ops, spool, &serviceProvisionerFake{}, time.Now).Run(ctx, p, queued); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error=%v", err)
	}
	stored, err := ops.Get(context.Background(), queued.ID)
	if err != nil || stored.Status != operation.Queued {
		t.Fatalf("operation=%#v err=%v", stored, err)
	}
	file, err := spool.Open(queued.ID)
	if err != nil {
		t.Fatalf("archive removed after failed persistence: %v", err)
	}
	_ = file.Close()
}

func TestHAFunctionRunAndResumePreserveArchiveWhenFailureCannotPersist(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "run", true: "resume"}[resume], func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "manager.db")
			database, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = database.Close() })
			p := contracts.Project{ID: "ha-fail-write", Name: "HA", Slug: "ha", Services: contracts.Services{Functions: true}, Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: contracts.LocalNodeID, Generation: 2}}
			if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{Services: p.Services}); err != nil {
				t.Fatal(err)
			}
			ops := operation.NewService(database, func() string { return "fail-write-op" }, time.Now)
			queued, err := ops.Create(context.Background(), p.ID, operation.Type(contracts.OperationDeployFunction))
			if err != nil {
				t.Fatal(err)
			}
			spool, err := NewSpool(filepath.Join(directory, "spool"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := spool.Store(queued.ID, bytes.NewBufferString("archive")); err != nil {
				t.Fatal(err)
			}
			raw, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(`CREATE TRIGGER reject_function_failure BEFORE UPDATE OF status ON operations WHEN NEW.status='FAILED' BEGIN SELECT RAISE(FAIL, 'forced failure write'); END`); err != nil {
				t.Fatal(err)
			}
			service := NewService(database, ops, spool, &serviceProvisionerFake{}, time.Now)
			if resume {
				err = service.Resume(context.Background(), func(context.Context, string) (contracts.Project, error) { return p, nil })
			} else {
				_, err = service.Run(context.Background(), p, queued)
			}
			if err == nil || !strings.Contains(err.Error(), "forced failure write") {
				t.Fatalf("error=%v", err)
			}
			stored, getErr := ops.Get(context.Background(), queued.ID)
			if getErr != nil || stored.Status != operation.Running {
				t.Fatalf("operation=%#v err=%v", stored, getErr)
			}
			file, openErr := spool.Open(queued.ID)
			if openErr != nil {
				t.Fatalf("archive removed: %v", openErr)
			}
			_ = file.Close()
		})
	}
}

func newHAFunctionsGuardFixture(t *testing.T) (*Service, *operation.Service, *Spool, contracts.Project, string) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	p := contracts.Project{ID: "ha-functions", Name: "HA", Slug: "ha", Services: contracts.Services{Functions: true}, Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: contracts.LocalNodeID, Generation: 2}}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{Services: p.Services}); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(database, func() string { return "ha-function-op" }, time.Now)
	directory := filepath.Join(t.TempDir(), "spool")
	spool, err := NewSpool(directory)
	if err != nil {
		t.Fatal(err)
	}
	return NewService(database, ops, spool, &serviceProvisionerFake{}, time.Now), ops, spool, p, directory
}
