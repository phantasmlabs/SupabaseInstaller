package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"time"
)

// The pre-promotion reservation and the final durable WAL were verified
// against the local sampler, not supplied by the recovery caller. Confirm the
// same fence against the actual successor before touching the source.
func (p RemoteReplicaPeer) shadowProof(claim PromotionClaim, flush uint64, current LeaderTerm) (HandoffEvidence, error) {
	candidate := claim.Candidate
	proof := HandoffEvidence{Previous: candidate.Source, Current: current, OldWriterIsolated: true, Synchronous: candidate.Synchronous, ReplayTimeline: candidate.ReplayTimeline, ReplayLSN: candidate.ReplayLSN, FlushLSN: flush}
	if !p.valid() || !p.acceptClaim(claim) || current.Revision <= claim.ReadRevision || current.Seat != candidate.Seat || flush < candidate.ReplayLSN ||
		current.ValidateHandoff(candidate.Source, &proof, p.Request.DCS.Workspace.Replication == "strict_sync") != nil {
		return HandoffEvidence{}, ErrRewindHandoff
	}
	return proof, nil
}

func (p RemoteReplicaPeer) stageRejoin(ctx context.Context, pin ReplicaPin, own WriterPinCheck, claim PromotionClaim, flush uint64, current LeaderTerm) (LocalRejoin, error) {
	proof, e := p.shadowProof(claim, flush, current)
	if e != nil || own == nil || !dockerID.MatchString(pin.container) || pin.previous != proof.Previous || pin.replay != claim.Candidate.ReplayLSN || p.Fence == nil || len(p.Witness) != ed25519.PublicKeySize {
		return LocalRejoin{}, ErrRewindHandoff
	}
	ctx, cancel := context.WithDeadline(ctx, p.Request.DCS.Trust.ExpiresAt)
	defer cancel()
	decision := PromotionDecision{candidate: claim.Candidate, vacancy: claim.DeletedAt, key: p.Witness, probe: p.Fence}
	isolated := func(ctx context.Context, h HandoffEvidence) error {
		if proof != h || !p.valid() {
			return ErrOldWriter
		}
		n, e := decision.isolation(ctx, current)
		if e != nil || n != flush {
			return ErrOldWriter
		}
		return nil
	}
	q := pin.request
	q.Action, q.Leader, q.Target = "ready", current.Seat, current.Seat
	clone, err := pin.runner.rejoinLocal(ctx, q, proof, isolated, own, pin.container)
	if err != nil {
		return clone, err
	}
	err = clone.detachShadow(ctx, proof, isolated, own, clone.Stop)
	return clone, err
}

// No client can use the clone. Stop the exact pinned shadow before publishing
// its volume, including when the enrollment is revoked while copying. Its WAL
// replay sample describes the last live check, not an active streaming seat.
func (c *LocalRejoin) detachShadow(ctx context.Context, proof HandoffEvidence, isolated func(context.Context, HandoffEvidence) error, own WriterPinCheck, stop func(context.Context) error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	if stop(cleanup) != nil {
		return ErrRewindQuarantine
	}
	c.ContainerID = ""
	streaming := c.Streaming
	c.Streaming = false
	if ctx.Err() != nil || c.Standby != c.pin || c.Standby.Leader != proof.Current || c.Standby.Seat != proof.Previous.Seat ||
		!streaming || !c.ReadOnly || !c.InRecovery || !c.TLS || c.Flush == 0 || c.Replay < c.Flush || c.Replay < proof.ReplayLSN {
		return ErrRewindHandoff
	}
	ctx, finish := context.WithTimeout(ctx, leaderLifetime)
	defer finish()
	checked := false
	err := own(ctx, func() error {
		if e := isolated(ctx, proof); e != nil {
			return e
		}
		checked = true
		return nil
	})
	if err != nil || !checked || ctx.Err() != nil {
		return ErrRewindHandoff
	}
	return nil
}
