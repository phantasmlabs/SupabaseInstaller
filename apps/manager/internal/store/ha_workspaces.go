package store

import (
	"context"

	"supabase-manager/internal/contracts"
)

func (t haDelivery) workspace() contracts.HAWorkspace {
	op := contracts.HAWorkspace{ID: t.ID, ServerID: t.ServerID, ManifestSHA256: t.ManifestSHA256, State: t.State,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt}
	for i, m := range t.Members {
		op.Members[i] = contracts.HAWorkspaceMember(m)
	}
	return op
}

// HAWorkspace includes removed tombstones. Their IDs cannot be reused.
func (s *Store) HAWorkspace(ctx context.Context, id string) (contracts.HAWorkspace, error) {
	t, err := s.haDelivery(ctx, workspaceKind, id)
	return t.workspace(), err
}
