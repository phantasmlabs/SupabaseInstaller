package deployment

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestQueuedOperationUsesPersistedTargetAfterRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := contracts.Project{ID: "bee", Name: "Bee", Slug: "bee"}
	if err := db.CreateProject(ctx, p, contracts.ProjectConfiguration{}); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(db, func() string { return "queued" }, time.Now)
	op, err := ops.Create(ctx, p.ID, operation.TypeStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	ops = operation.NewService(reopened, nil, time.Now)
	queued, err := ops.Get(ctx, op.ID)
	if err != nil || queued.Status != operation.Queued {
		t.Fatalf("queued operation after restart = %+v, %v", queued, err)
	}
	if err := RequireOperation(ctx, reopened, p.ID, queued); err != nil {
		t.Fatal(err)
	}
	if err := RequireOperation(ctx, reopened, "different", queued); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("wrong project admitted: %v", err)
	}
	if _, err := reopened.DB().Exec("UPDATE project_deployments SET generation=2 WHERE project_id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	cause := RequireOperation(ctx, reopened, p.ID, queued)
	if !errors.Is(cause, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("changed generation admitted: %v", cause)
	}
	rejected, err := Reject(ctx, ops, queued, cause)
	if !errors.Is(err, cause) || rejected.Status != operation.Failed || rejected.CurrentStep != "SELECT_DEPLOYMENT" {
		t.Fatalf("operation rejection = %+v, %v", rejected, err)
	}
}
