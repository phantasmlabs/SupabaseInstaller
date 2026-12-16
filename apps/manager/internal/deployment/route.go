package deployment

import (
	"context"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

// Binding exists for one admission or worker invocation. A nil remote client
// is legal only after resolving the exact original local deployment.
type Binding struct {
	Target store.Target
	nodes.Runtime
}

func Resolve(ctx context.Context, db *store.Store, registry *nodes.Service, projectID, operationID string) (context.Context, Binding, error) {
	if db == nil || projectID == "" {
		return ctx, Binding{}, contracts.ErrDeploymentUnavailable
	}
	target, err := db.ResolveTarget(ctx, projectID, operationID)
	if err != nil {
		return ctx, Binding{}, err
	}

	b := Binding{Target: target}
	if target.Deployment.ValidateLocal() != nil {
		if registry == nil {
			return ctx, Binding{}, contracts.ErrDeploymentUnavailable
		}
		b.Runtime, err = registry.Runtime(ctx, target, operationID)
		if err != nil {
			return ctx, Binding{}, err
		}
	}
	ctx = store.WithTarget(ctx, target)
	return ctx, b, nil
}

func Project(ctx context.Context, db *store.Store, registry *nodes.Service, p contracts.Project, op *operation.Operation) (context.Context, Binding, error) {
	operationID := ""
	if op != nil {
		if p.ID != op.ProjectID || op.ID == "" {
			return ctx, Binding{}, contracts.ErrDeploymentUnavailable
		}
		operationID = op.ID
	}
	ctx, b, err := Resolve(ctx, db, registry, p.ID, operationID)
	if err != nil {
		return ctx, Binding{}, err
	}
	if (p.Slug != "" && p.Slug != b.Target.Slug) ||
		(p.Deployment != (contracts.ProjectDeployment{}) && p.Deployment != b.Target.Deployment) ||
		(b.Client != nil && (p.Slug == "" || p.Deployment != b.Target.Deployment)) {
		return ctx, Binding{}, contracts.ErrDeploymentUnavailable
	}
	return ctx, b, nil
}
