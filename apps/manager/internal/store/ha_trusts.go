package store

import (
	"context"

	"supabase-manager/internal/contracts"
)

func trustDelivery(t contracts.HATrust) haDelivery {
	d := haDelivery{ID: t.ID, ServerID: t.ServerID, ManifestSHA256: t.ManifestSHA256, State: t.State,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, ExpiresAt: t.ExpiresAt}
	for i, m := range t.Members {
		d.Members[i] = haDeliveryMember(m)
	}
	return d
}

func (t haDelivery) trust() contracts.HATrust {
	op := contracts.HATrust{ID: t.ID, ServerID: t.ServerID, ManifestSHA256: t.ManifestSHA256, State: t.State,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, ExpiresAt: t.ExpiresAt}
	for i, m := range t.Members {
		op.Members[i] = contracts.HATrustMember(m)
	}
	return op
}

// BeginHATrust claims all three seats before distributing credentials.
func (s *Store) BeginHATrust(ctx context.Context, server contracts.HAServer, report contracts.HAPreflightReport, op contracts.HATrust) error {
	return s.beginHADelivery(ctx, trustKind, server, report, trustDelivery(op))
}

// HATrust includes removed tombstones. Their IDs cannot be reused.
func (s *Store) HATrust(ctx context.Context, id string) (contracts.HATrust, error) {
	t, err := s.haDelivery(ctx, trustKind, id)
	return t.trust(), err
}

// HATrusts lists all operations awaiting removal.
// Expired attempts still need cleanup on each Agent.
func (s *Store) HATrusts(ctx context.Context) ([]contracts.HATrust, error) {
	return listHADeliveries(ctx, s.db, trustKind, haDelivery.trust)
}

func (s *Store) UpdateHATrust(ctx context.Context, before, after contracts.HATrust) error {
	return s.updateHADelivery(ctx, trustKind, trustDelivery(before), trustDelivery(after))
}
