package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"sync"
	"time"

	"supabase-manager/internal/contracts"
)

// DistributedTakeover is a one-term controller with no local Docker access.
// Endpoints are provisioned independently of the leader election. Keep the
// controller ownership lock separate from each Agent's lifecycle lock.
type DistributedTakeover struct {
	DCS           EtcdVacancyObserver
	Fence         RemoteFencePeer
	Witness       ed25519.PublicKey
	Standbys      [2]RemoteReplicaPeer
	Writers       [2]WriterGrantPeer
	WithOwnership WriterPinCheck
	Alert         func(error)
	OnArmed       func()
}

type standbyEndpoint interface {
	Sample(context.Context) (ReplicaProgress, error)
	Promote(context.Context, PromotionClaim) error
	Observe(context.Context) (LeaderObservation, error)
}

type standbyPair struct {
	requests  [2]contracts.HASwitchRequest
	endpoints [2]standbyEndpoint
}

// Parallel observations are ordered by the locally provisioned seats, never
// by response order. A failed or mismatched response invalidates the pair.
func (p standbyPair) sample(ctx context.Context) ([2]ReplicaProgress, error) {
	var results [2]ReplicaProgress
	var errs [2]error
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for i, ep := range p.endpoints {
		wg.Go(func() {
			r, err := ep.Sample(ctx)
			if err != nil || r.Seat != p.requests[i].DCS.Workspace.Seat || r.Source.Seat != p.requests[i].Leader || r.Source.Scope != p.requests[i].DCS.Workspace.Scope || r.Source.SystemID != p.requests[i].SystemID || !r.ReadOnlyRecovery || !r.Eligible {
				errs[i] = ErrCandidate
				cancel()
				return
			}
			r.Synchronous = false // only authoritative DCS history may set this
			results[i] = r
		})
	}
	wg.Wait()
	if ctx.Err() != nil || errs[0] != nil || errs[1] != nil || results[0].Source != results[1].Source {
		return [2]ReplicaProgress{}, ErrCandidate
	}
	return results, nil
}

func (p standbyPair) target(seat string) (standbyEndpoint, contracts.HASwitchRequest, error) {
	for i, q := range p.requests {
		if q.DCS.Workspace.Seat == seat {
			q.Action, q.Leader, q.Target = "ready", seat, seat
			return p.endpoints[i], q, nil
		}
	}
	return nil, contracts.HASwitchRequest{}, ErrCandidate
}

func (d DistributedTakeover) valid(now time.Time) bool {
	prev := d.DCS.Previous
	if !d.DCS.valid() || d.Fence.Previous != prev || len(d.Witness) != ed25519.PublicKeySize || d.WithOwnership == nil || d.Alert == nil {
		return false
	}
	a, b := d.Standbys[0], d.Standbys[1]
	x, y := a.Request, b.Request
	u, v := x.DCS.Workspace, y.DCS.Workspace
	if u.Seat == v.Seat || u.NodeID == v.NodeID || u.ManifestSHA256 != v.ManifestSHA256 || u.Generation != v.Generation || u.Replication != v.Replication || u.Placements != v.Placements || x.DCS.ID != y.DCS.ID || x.PrimaryID != y.PrimaryID || x.SeedID != y.SeedID || a.TLS.Address == b.TLS.Address || a.TLS.PeerSHA256 == b.TLS.PeerSHA256 {
		return false
	}
	for _, p := range d.Standbys {
		q := p.Request
		w := q.DCS.Workspace
		if p.TLS.Previous != prev || p.TLS.Address == d.Fence.Address || p.TLS.PeerSHA256 == d.Fence.PeerSHA256 || q.Leader != prev.Seat || q.Target != prev.Seat || q.Action != "inspect" || q.SystemID != prev.SystemID || w.Scope != prev.Scope || w.Seat == prev.Seat || !q.ValidAt(now) || w.Placements[w.Seat[0]-'A'].WriterPort < 1024 {
			return false
		}
	}
	for _, r := range d.Writers {
		if r.TLS.Previous != prev || r.Manifest != u.ManifestSHA256 || r.Generation != u.Generation || r.Strict != (u.Replication == "strict_sync") {
			return false
		}
	}
	return true
}

func (d DistributedTakeover) Run(ctx context.Context, key ed25519.PrivateKey) (HandoffEvidence, error) {
	return d.start(ctx, key, false)
}

// RunResident waits for both services to start. Once a promotion has been
// submitted it must never be retried, even on a lost response.
func (d DistributedTakeover) RunResident(ctx context.Context, key ed25519.PrivateKey) (HandoffEvidence, error) {
	return d.start(ctx, key, true)
}

func (d DistributedTakeover) start(ctx context.Context, key ed25519.PrivateKey, resident bool) (HandoffEvidence, error) {
	var zero HandoffEvidence
	if !d.valid(time.Now()) || ctx.Err() != nil {
		return zero, ErrCandidate
	}
	issuer, err := NewRemoteWriterIssuer(key, d.Writers[0], d.Writers[1])
	if err != nil || !issuer.valid(d.Witness) {
		return zero, ErrWriterIngress
	}
	probe, err := d.Fence.Probe(d.Witness)
	if err != nil {
		return zero, err
	}
	deadline := d.Fence.ExpiresAt
	for i, p := range d.Standbys {
		for _, t := range []time.Time{p.TLS.ExpiresAt, p.Request.DCS.Trust.ExpiresAt, d.Writers[i].TLS.ExpiresAt} {
			if t.Before(deadline) {
				deadline = t
			}
		}
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		pair, e := d.bind(ctx)
		if e == nil {
			if d.OnArmed != nil {
				d.OnArmed()
			}
			return d.run(ctx, pair, issuer, probe, resident)
		}
		if !resident {
			return zero, e
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		d.Alert(e)
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (d DistributedTakeover) bind(ctx context.Context) (standbyPair, error) {
	var pair standbyPair
	armed := false
	reason := "ownership"
	err := d.WithOwnership(ctx, func() error {
		sample, stop := context.WithTimeout(ctx, leaderLifetime)
		defer stop()
		var wg sync.WaitGroup
		var errs [2]error
		for i, p := range d.Standbys {
			wg.Go(func() {
				pin, e := p.Pin(sample)
				if e != nil {
					errs[i] = e
					stop()
					return
				}
				pair.requests[i], pair.endpoints[i] = p.Request, &pin
			})
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil || sample.Err() != nil {
			reason = "replica_pin"
			return ErrCandidate
		}
		vacant, e := d.DCS.vacant(sample)
		if e != nil || vacant {
			reason = "dcs_unverified"
			return ErrLeadershipUnknown
		}
		armed = true
		return nil
	})
	if !armed || err != nil || ctx.Err() != nil {
		return standbyPair{}, failoverFailure{reason, ErrLeadershipUnknown}
	}
	return pair, nil
}

func (d DistributedTakeover) run(ctx context.Context, pair standbyPair, issuer WriterGrantIssuer, probe IsolationProbe, resident bool) (HandoffEvidence, error) {
	o := d.DCS
	o.Sample = func(ctx context.Context) ([2]ReplicaProgress, error) { return pair.sample(ctx) }
	replication := pair.requests[0].DCS.Workspace.Replication
	o.StrictSync = replication == "strict_sync"
	c := LocalFailover{DCS: o, WithOwnership: d.WithOwnership, Alert: d.Alert, Witness: append(ed25519.PublicKey(nil), d.Witness...)}
	c.ClaimAndPromote = func(ctx context.Context, q PromotionClaim) error {
		ep, _, e := pair.target(q.Candidate.Seat)
		if e != nil || q.Candidate.Source != o.Previous {
			return ErrCandidate
		}
		return ep.Promote(ctx, q)
	}
	var deleted int64
	policy := FailoverPolicy{Previous: o.Previous, Replication: replication, Witness: c.Witness, Observe: o.Observe, Fence: func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		n, s, e := probe(ctx, q)
		if e == nil {
			deleted = q.DeletedAt
		}
		return n, s, e
	}}
	observe := func(ctx context.Context, seat string) (LeaderObservation, error) {
		ep, _, e := pair.target(seat)
		if e != nil {
			return LeaderObservation{}, e
		}
		return ep.Observe(ctx)
	}
	// A restarted sampler has a new session. Rebind only while the
	// original lease is still live; a vacancy can never enroll a new peer.
	nextBind := time.Now().Add(15 * time.Second)
	vacant := func(ctx context.Context) (bool, error) {
		empty, e := o.vacant(ctx)
		if !resident || empty || e != nil || time.Now().Before(nextBind) {
			return empty, e
		}
		nextBind = time.Now().Add(15 * time.Second)
		fresh, e := d.bind(ctx)
		if e != nil {
			return false, e
		}
		pair = fresh
		return false, nil
	}
	h, e := c.watch(ctx, policy, vacant, o.reserve, observe, time.Second)
	if e != nil {
		return HandoffEvidence{}, e
	}
	ep, q, e := pair.target(h.Current.Seat)
	if e != nil {
		return h, ErrReconcilePromotion
	}
	return h, c.renewRemote(ctx, issuer, q, h, deleted, probe, ep.Observe)
}

// ValidateEnrollment performs the installer's offline checks without opening
// sockets, acquiring a lease or touching the database.
func (d DistributedTakeover) ValidateEnrollment(key ed25519.PrivateKey) error {
	if !d.valid(time.Now()) {
		return ErrCandidate
	}
	issuer, e := NewRemoteWriterIssuer(key, d.Writers[0], d.Writers[1])
	if e != nil || !issuer.valid(d.Witness) {
		return ErrWriterIngress
	}
	if _, e = d.Fence.Probe(d.Witness); e != nil {
		return e
	}
	for _, p := range d.Standbys {
		if _, e = p.TLS.tlsConfig(false); e != nil {
			return ErrCandidate
		}
	}
	return nil
}
