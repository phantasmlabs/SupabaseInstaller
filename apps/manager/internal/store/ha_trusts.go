package store

import (
	"context"

	"supabase-manager/internal/contracts"
)

func (t haDelivery) trust() contracts.HATrust {
	op := contracts.HATrust{ID: t.ID, ServerID: t.ServerID, ManifestSHA256: t.ManifestSHA256, State: t.State,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, ExpiresAt: t.ExpiresAt}
	for i, m := range t.Members {
		op.Members[i] = contracts.HATrustMember(m)
	}
	return op
}

// HATrust includes removed tombstones. Their IDs cannot be reused.
func (s *Store) HATrust(ctx context.Context, id string) (contracts.HATrust, error) {
	t, err := s.haDelivery(ctx, trustKind, id)
	return t.trust(), err
}
