package nodes

import (
	"context"
	"errors"
	"slices"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/nodeapi"

	"supabase-manager/internal/contracts"
)

var ErrHATrustRotationUnsupported = errors.New("Agent does not support HA trust rotation")

// StageRotation returns a digest to persist and recheck before reloading any service.
// A lost response can be retried with exactly the same two installed generations.
func (s *Service) StageRotation(ctx context.Context, current, next contracts.HATrustRequest) (string, error) {
	return s.trustRotation(ctx, contracts.HATrustRotationRequest{Current: current, Next: next, Action: "stage"})
}

// CheckRotation never creates a missing overlap record.
func (s *Service) CheckRotation(ctx context.Context, current, next contracts.HATrustRequest, digest string) error {
	_, err := s.trustRotation(ctx, contracts.HATrustRotationRequest{Current: current, Next: next, Action: "check", Digest: digest})
	return err
}

func (s *Service) trustRotation(ctx context.Context, op contracts.HATrustRotationRequest) (string, error) {
	if s == nil || !op.ValidAt(s.now()) {
		return "", ErrInvalid
	}
	peer := contracts.HAPrepareRequest{NodeID: op.Current.NodeID, Generation: op.Current.Generation, ExpiresAt: op.Current.ExpiresAt}
	var result haRPCResponse
	if err := s.haRPCResult(ctx, peer, op, &result); err != nil {
		return "", err
	}
	return result.rotation, nil
}

var ErrHAPostgresReloadUnsupported = errors.New("Agent has no PostgreSQL reload endpoint")

// ReloadPostgresSeat dispatches one locally authorized transition. Do not
// advance any other seat after a lost or mismatched receipt.
func (s *Service) ReloadPostgresSeat(ctx context.Context, q nodeapi.PostgresReloadRequest) error {
	phases := []hatruststore.ReloadPhase{hatruststore.CurrentOnly, hatruststore.CurrentOverlap, hatruststore.NextOverlap, hatruststore.NextOnly}
	i, j := slices.Index(phases, q.From), slices.Index(phases, q.To)
	if s == nil || q.Pair.Action != "check" || !q.Pair.ValidAt(s.now()) || i < 0 || j < 0 || (i-j != 1 && j-i != 1) {
		return ErrInvalid
	}
	c := q.Pair.Current
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: c.NodeID, Generation: c.Generation, ExpiresAt: c.ExpiresAt}, q)
}
