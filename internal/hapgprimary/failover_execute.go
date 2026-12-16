package hapgprimary

import (
	"context"
	"time"
)

// PromotionClaim identifies a single observed vacancy. A trusted local
// executor must atomically claim this exact vacancy, exclude maintenance,
// and check the candidate's identity and health before promoting. A compare
// against a missing leader key alone does not fence an ABA change.
type PromotionClaim struct {
	Candidate               ReplicaProgress
	DeletedAt, ReadRevision int64
}

// PromotionExecutor is local trusted wiring, not a remote request. If either
// callback is missing or an RPC outcome is ambiguous, never retry a promotion
// or grant write access. Reconcile the actual term independently.
type PromotionExecutor struct {
	ClaimAndPromote func(context.Context, PromotionClaim) error
	ObservePromoted func(context.Context, string) (LeaderObservation, error)
}

// ExecutePromotion performs at most one promotion attempt. A result is usable
// only after a fresh DCS/SQL observation and independent fence confirmation.
func (p FailoverPolicy) ExecutePromotion(ctx context.Context, x PromotionExecutor) (HandoffEvidence, error) {
	var zero HandoffEvidence
	if x.ClaimAndPromote == nil || x.ObservePromoted == nil {
		return zero, ErrLeadershipUnknown
	}
	d, err := p.Decide(ctx)
	if err != nil {
		return zero, err
	}
	ctx, cancel := context.WithDeadline(ctx, d.until)
	defer cancel()
	candidate, err := d.Candidate()
	if err != nil || ctx.Err() != nil {
		return zero, ErrLeadershipUnknown
	}
	if x.ClaimAndPromote(ctx, PromotionClaim{Candidate: candidate, DeletedAt: d.vacancy, ReadRevision: d.observed}) != nil || ctx.Err() != nil {
		return zero, ErrLeadershipUnknown
	}
	claimed := time.Now()
	live, err := x.ObservePromoted(ctx, candidate.Seat)
	if err != nil || ctx.Err() != nil || live.started.Before(claimed) {
		return zero, ErrLeadershipUnknown
	}
	return d.Confirm(ctx, live)
}
