package store

import (
	"context"

	"supabase-manager/internal/contracts"
)

func workspaceDelivery(t contracts.HAWorkspace) haDelivery {
	d := haDelivery{ID: t.ID, ServerID: t.ServerID, ManifestSHA256: t.ManifestSHA256, State: t.State,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt}
	for i, m := range t.Members {
		d.Members[i] = haDeliveryMember(m)
	}
	return d
}

func (t haDelivery) workspace() contracts.HAWorkspace {
	op := contracts.HAWorkspace{ID: t.ID, ServerID: t.ServerID, ManifestSHA256: t.ManifestSHA256, State: t.State,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt}
	for i, m := range t.Members {
		op.Members[i] = contracts.HAWorkspaceMember(m)
	}
	return op
}

// BeginHAWorkspace claims all three seats before preparing the empty runtime directories.
func (s *Store) BeginHAWorkspace(ctx context.Context, server contracts.HAServer, report contracts.HAPreflightReport, op contracts.HAWorkspace) error {
	return s.beginHADelivery(ctx, workspaceKind, server, report, workspaceDelivery(op))
}

// HAWorkspace includes removed tombstones. Their IDs cannot be reused.
func (s *Store) HAWorkspace(ctx context.Context, id string) (contracts.HAWorkspace, error) {
	t, err := s.haDelivery(ctx, workspaceKind, id)
	return t.workspace(), err
}

// HAWorkspaces lists all operations awaiting removal.
// A workspace does not expire when certificates are rotated.
func (s *Store) HAWorkspaces(ctx context.Context) ([]contracts.HAWorkspace, error) {
	return listHADeliveries(ctx, s.db, workspaceKind, haDelivery.workspace)
}

func (s *Store) UpdateHAWorkspace(ctx context.Context, before, after contracts.HAWorkspace) error {
	return s.updateHADelivery(ctx, workspaceKind, workspaceDelivery(before), workspaceDelivery(after))
}
