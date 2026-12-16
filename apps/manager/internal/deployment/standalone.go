// Package deployment selects and fences the runtime for a persisted project.
package deployment

import (
	"context"
	"errors"
	"fmt"

	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func RequireStandalone(ctx context.Context, db *store.Store, projectID string) error {
	_, _, err := Resolve(ctx, db, nil, projectID, "")
	return err
}

// RequireOperation rechecks the mapping when a worker starts, even when the
// request or the project snapshot predates a Manager restart.
func RequireOperation(ctx context.Context, db *store.Store, projectID string, op operation.Operation) error {
	if projectID != op.ProjectID {
		return contracts.ErrDeploymentUnavailable
	}
	_, _, err := Project(ctx, db, nil, contracts.Project{ID: projectID}, &op)
	return err
}

// Reject records routing failures without invoking runtime rollback. Callers
// must retain any staged inputs until the failure is durably recorded.
func Reject(ctx context.Context, operations *operation.Service, op operation.Operation, cause error) (operation.Operation, error) {
	if err := ctx.Err(); err != nil {
		return op, err
	}
	if operations == nil || (!errors.Is(cause, contracts.ErrDeploymentUnavailable) && !errors.Is(cause, store.ErrNodeUnavailable)) {
		return op, cause
	}
	if op.Status == operation.Queued {
		if err := operations.Start(ctx, op.ID); err != nil {
			return op, fmt.Errorf("start rejected operation: %w", err)
		}
	}
	failure := contracts.ErrDeploymentUnavailable
	if errors.Is(cause, store.ErrNodeUnavailable) {
		failure = store.ErrNodeUnavailable
	}
	if err := operations.Fail(ctx, op.ID, "SELECT_DEPLOYMENT", failure); err != nil {
		return op, fmt.Errorf("persist rejected operation: %w", err)
	}
	latest, err := operations.Get(ctx, op.ID)
	if err != nil {
		return op, err
	}
	return latest, cause
}
