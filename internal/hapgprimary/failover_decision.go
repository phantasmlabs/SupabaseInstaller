package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"time"

	"supabase-manager/internal/haconfig"
)

// Vacancy is a trusted local observation. The adapter must establish the last
// leader's deletion revision from uninterrupted DCS history and verify key
// absence by a linearizable read. Missing history, pause, maintenance, a
// scheduled switch or any newer leader must never set ElectionAllowed.
type Vacancy struct {
	Previous                LeaderTerm
	DeletedAt, ReadRevision int64
	ElectionAllowed         bool
	Replicas                [2]ReplicaProgress
}

// Source identifies the last confirmed upstream term. Eligibility requires
// matching SQL and Patroni identity, healthy storage and no nofailover tag.
// Never infer a synchronous designation from low lag.
type ReplicaProgress struct {
	Seat                                    string
	Source                                  LeaderTerm
	ReplayTimeline                          uint32
	ReplayLSN                               uint64
	Eligible, ReadOnlyRecovery, Synchronous bool
}

// IsolationChallenge is generated locally for each probe. Current is zero
// before promotion and is the actual new term during admission.
type IsolationChallenge struct {
	Nonce             [32]byte
	Previous, Current LeaderTerm
	DeletedAt         int64
	Candidate         string
}

// SigningBytes is for the independent fencing provider. Sign only after
// observing a durable fence against this exact former writer and obtaining
// its final durable flush position. A missing lease cannot prove either.
func (c IsolationChallenge) SigningBytes(flush uint64) []byte {
	b, _ := json.Marshal(struct {
		Domain        string
		Challenge     IsolationChallenge
		FinalFlushLSN uint64
	}{"supabase-manager/pg-writer-isolated/v1", c, flush})
	return b
}

// IsolationProbe contacts the separately administered provider. For a nonzero
// Current it must also verify this is the first leader after DeletedAt, with
// no intervening lease. Refuse when ownership or history cannot be established.
type IsolationProbe func(context.Context, IsolationChallenge) (finalFlushLSN uint64, signature []byte, err error)

// FailoverPolicy is trusted node configuration. Neither the verification key
// nor the observation callbacks may come from a promotion request.
type FailoverPolicy struct {
	Previous    LeaderTerm
	Replication string
	Witness     ed25519.PublicKey
	Observe     func(context.Context) (Vacancy, error)
	Fence       IsolationProbe
}

// PromotionDecision is advisory only. The executor must still atomically
// claim the same DCS vacancy and serialize with maintenance before promotion.
// Never turn this into an authorization for a writer listener.
type PromotionDecision struct {
	candidate         ReplicaProgress
	vacancy, observed int64
	decided           time.Time
	flush             uint64
	strict            bool
	until             time.Time
	key               ed25519.PublicKey
	probe             IsolationProbe
}

func (d PromotionDecision) Candidate() (ReplicaProgress, error) {
	if !time.Now().Before(d.until) {
		return ReplicaProgress{}, ErrLeadershipUnknown
	}
	return d.candidate, nil
}

func (d PromotionDecision) VacancyRevision() int64 { return d.vacancy }

func (d PromotionDecision) isolation(ctx context.Context, current LeaderTerm) (uint64, error) {
	q := IsolationChallenge{Previous: d.candidate.Source, Current: current, DeletedAt: d.vacancy, Candidate: d.candidate.Seat}
	rand.Read(q.Nonce[:])
	lsn, sig, err := d.probe(ctx, q)
	if err != nil || ctx.Err() != nil || lsn == 0 || !ed25519.Verify(d.key, q.SigningBytes(lsn), sig) {
		return 0, ErrOldWriter
	}
	return lsn, nil
}

func (p FailoverPolicy) best(v Vacancy) (ReplicaProgress, error) {
	var best ReplicaProgress
	if !v.ElectionAllowed || v.Previous != p.Previous || v.DeletedAt <= p.Previous.Revision || v.ReadRevision < v.DeletedAt {
		return best, ErrLeadershipUnknown
	}
	if v.Replicas[0].Seat != "" && v.Replicas[0].Seat == v.Replicas[1].Seat {
		return best, failoverFailure{"replica_identity", ErrCandidate}
	}
	missingSync := false
	for _, r := range v.Replicas {
		if !r.Eligible {
			continue
		}
		if (r.Seat != "A" && r.Seat != "B" && r.Seat != "C") || r.Seat == p.Previous.Seat || r.Source != p.Previous || !r.ReadOnlyRecovery || r.ReplayTimeline != p.Previous.Timeline {
			return ReplicaProgress{}, failoverFailure{"replica_identity", ErrCandidate}
		}
		if r.ReplayLSN == 0 {
			continue
		}
		if p.Replication == "strict_sync" && !r.Synchronous {
			missingSync = true
			continue
		}
		if r.ReplayLSN > best.ReplayLSN || r.ReplayLSN == best.ReplayLSN && r.Seat < best.Seat {
			best = r
		}
	}
	if best.Seat == "" {
		if missingSync {
			return best, failoverFailure{"sync_unverified", ErrCandidate}
		}
		return best, ErrCandidate
	}
	return best, nil
}

func (p FailoverPolicy) Decide(ctx context.Context) (PromotionDecision, error) {
	var zero PromotionDecision
	if ctx.Err() != nil || !p.Previous.valid() || p.Observe == nil || (p.Replication != "strict_sync" && p.Replication != "async") {
		return zero, ErrLeadershipUnknown
	}
	if p.Fence == nil || len(p.Witness) != ed25519.PublicKeySize {
		return zero, ErrOldWriter
	}
	key := append(ed25519.PublicKey(nil), p.Witness...)
	until := time.Now().Add(leaderLifetime)
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	before, err := p.Observe(ctx)
	if err != nil || ctx.Err() != nil {
		return zero, observationFailure(err)
	}
	first, err := p.best(before)
	if err != nil {
		return zero, err
	}
	d := PromotionDecision{candidate: first, strict: p.Replication == "strict_sync", vacancy: before.DeletedAt, until: until, key: key, probe: p.Fence}
	d.flush, err = d.isolation(ctx, LeaderTerm{})
	if err != nil {
		return zero, err
	}
	after, err := p.Observe(ctx)
	if err != nil || ctx.Err() != nil || after.DeletedAt != before.DeletedAt || after.ReadRevision < before.ReadRevision {
		return zero, observationFailure(err)
	}
	last, err := p.best(after)
	if err != nil {
		return zero, err
	}
	switch {
	case last.Seat != first.Seat:
		return zero, failoverFailure{"candidate_changed", ErrCandidate}
	case last.ReplayLSN < first.ReplayLSN:
		return zero, failoverFailure{"replay_regressed", ErrCandidate}
	case last.ReplayLSN > d.flush:
		return zero, failoverFailure{"replay_ahead", ErrCandidate}
	case d.flush-last.ReplayLSN > haconfig.MaxFailoverLagBytes || d.strict && last.ReplayLSN != d.flush:
		return zero, failoverFailure{"replay_lag", ErrCandidate}
	}
	d.observed, d.decided = after.ReadRevision, time.Now()
	if ctx.Err() != nil || !d.decided.Before(d.until) {
		return zero, ErrLeadershipUnknown
	}
	d.candidate = last
	return d, nil
}

// Confirm requires a separate live SQL/Patroni/DCS observation and a new
// signature bound to its actual term. It does not trust a claimed promotion.
func (d PromotionDecision) Confirm(ctx context.Context, o LeaderObservation) (HandoffEvidence, error) {
	var zero HandoffEvidence
	now := time.Now()
	if !now.Before(d.until) || ctx.Err() != nil || o.strict != d.strict || o.term.Seat != d.candidate.Seat || o.started.Before(d.decided) || o.term.Revision <= d.observed || o.ready(o.term, nil, now) != nil {
		return zero, ErrLeadershipUnknown
	}
	proof := HandoffEvidence{Previous: d.candidate.Source, Current: o.term, OldWriterIsolated: true, Synchronous: d.candidate.Synchronous, ReplayTimeline: d.candidate.ReplayTimeline, FlushLSN: d.flush, ReplayLSN: d.candidate.ReplayLSN}
	if err := o.Ready(proof.Previous, &proof); err != nil {
		return zero, err
	}
	ctx, cancel := context.WithDeadline(ctx, d.until)
	defer cancel()
	if lsn, err := d.isolation(ctx, o.term); err != nil || lsn != d.flush {
		return zero, ErrOldWriter
	}
	if ctx.Err() != nil || !time.Now().Before(d.until) || o.Ready(proof.Previous, &proof) != nil {
		return zero, ErrLeadershipUnknown
	}
	return proof, nil
}
