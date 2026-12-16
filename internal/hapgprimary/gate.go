package hapgprimary

import (
	"context"
	"sync"
	"time"

	"supabase-manager/internal/contracts"
)

// HandoffProbe must recheck the fence on every call. A successful promotion
// alone never proves that the former writer has lost access to the data.
type HandoffProbe func(context.Context, LeaderTerm, LeaderTerm) (HandoffEvidence, error)

// WriterGate controls admission for a single local application generation.
// Create a new gate after independently persisting a new trusted writer.
// A gate never promotes PostgreSQL or infers a new trust anchor.
type WriterGate struct {
	previous     LeaderTerm
	localSeat    string
	expires      time.Time
	observe      func(context.Context) (LeaderObservation, error)
	proof        HandoffProbe
	permitExpiry func(context.Context, LeaderTerm) (time.Time, error)

	mu      sync.Mutex
	started bool
	seen    LeaderTerm
	invalid bool
	reason  error
	permit  context.Context
	cancel  context.CancelFunc
	until   time.Time
	timer   *time.Timer
}

func (r Runner) NewWriterGate(q contracts.HASwitchRequest, previous LeaderTerm, proof HandoffProbe) (*WriterGate, error) {
	w := q.DCS.Workspace
	if q.Action != "ready" || q.Leader != w.Seat || !q.ValidAt(time.Now()) || !previous.valid() || previous.Scope != w.Scope || previous.SystemID != q.SystemID {
		return nil, ErrLeadershipUnknown
	}
	return &WriterGate{localSeat: w.Seat, previous: previous, expires: q.DCS.Trust.ExpiresAt, proof: proof, observe: func(ctx context.Context) (LeaderObservation, error) { return r.ObserveLeader(ctx, q) }}, nil
}

// LimitPermit bounds each renewal by a short-lived external authorization.
// It can only narrow the local leadership proof, never replace or extend it.
func (g *WriterGate) LimitPermit(expiry func(context.Context, LeaderTerm) (time.Time, error)) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.started || expiry == nil || g.permitExpiry != nil {
		return ErrWriterIngress
	}
	g.permitExpiry = expiry
	return nil
}

// Permit supplies a shared cancellation signal for work admitted in the
// current uninterrupted interval. Stop serving on Done and reacquire before
// admitting new work. Renewals never revive a revoked permit.
func (g *WriterGate) Permit() (LeaderTerm, context.Context, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reason != nil {
		return LeaderTerm{}, nil, g.reason
	}
	if g.permit == nil || g.permit.Err() != nil || !time.Now().Before(g.until) {
		g.revoke(ErrLeadershipUnknown)
		return LeaderTerm{}, nil, ErrLeadershipUnknown
	}
	return g.seen, g.permit, nil
}

func (g *WriterGate) Ready() error {
	_, _, err := g.Permit()
	return err
}

// Caller holds mu. An independent expiry timer withdraws permission even
// when the next Docker or fencing call is stuck.
func (g *WriterGate) revoke(reason error) {
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	if g.cancel != nil {
		g.cancel()
		g.cancel = nil
	}
	g.permit = nil
	g.reason = reason
}

func (g *WriterGate) refresh(ctx context.Context) {
	sample, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	o, err := g.observe(sample)
	g.mu.Lock()
	if err != nil || sample.Err() != nil || o.ready(o.term, nil, time.Now()) != nil || o.term.Cluster != g.previous.Cluster || o.term.SystemID != g.previous.SystemID || o.term.Scope != g.previous.Scope {
		g.revoke(ErrLeadershipUnknown)
		g.mu.Unlock()
		return
	}
	// A different lease after observing this local leader requires a new
	// independently pinned handoff. Reject a stale return to the original one.
	if g.seen.valid() && g.seen != o.term {
		g.invalid = true
		g.revoke(ErrLeadershipUnknown)
		g.mu.Unlock()
		return
	}
	g.seen = o.term
	g.mu.Unlock()
	var proof *HandoffEvidence
	if o.term != g.previous && g.proof != nil {
		evidence, e := g.proof(sample, g.previous, o.term)
		if e == nil {
			proof = &evidence
		}
	}
	until := o.started.Add(leaderLifetime)
	if g.expires.Before(until) {
		until = g.expires
	}
	if g.permitExpiry != nil {
		expiry, e := g.permitExpiry(sample, o.term)
		if e != nil {
			until = time.Time{}
		} else if expiry.Before(until) {
			until = expiry
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if sample.Err() != nil || !now.Before(until) {
		g.revoke(ErrLeadershipUnknown)
		return
	}
	if err := o.ready(g.previous, proof, now); err != nil {
		g.revoke(err)
		return
	}
	if !now.Before(g.until) {
		g.revoke(ErrLeadershipUnknown)
	}
	if g.permit == nil {
		g.permit, g.cancel = context.WithCancel(ctx)
	}
	g.reason = nil
	g.until = until
	if g.timer != nil {
		g.timer.Stop()
	}
	g.timer = time.AfterFunc(time.Until(g.until), func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if !time.Now().Before(g.until) {
			g.revoke(ErrLeadershipUnknown)
		}
	})
}

// Run samples immediately, then every two seconds. Transient errors close
// admission but are retried. Replacing a lease or expiring trust is terminal.
// Each gate is single-use, including after shutdown.
func (g *WriterGate) Run(ctx context.Context) error {
	g.mu.Lock()
	if g.started || g.observe == nil || !g.previous.valid() {
		g.mu.Unlock()
		return ErrLeadershipUnknown
	}
	g.started = true
	g.mu.Unlock()
	defer func() { g.mu.Lock(); defer g.mu.Unlock(); g.revoke(ErrLeadershipUnknown) }()
	ctx, cancel := context.WithDeadline(ctx, g.expires)
	defer cancel()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		g.refresh(ctx)
		if g.invalid {
			return ErrLeadershipUnknown
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return ctx.Err()
}
