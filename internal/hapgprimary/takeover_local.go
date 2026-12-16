package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"net/netip"
	"sync"
	"time"

	"supabase-manager/internal/contracts"
)

// LocalTakeover owns one or two private listeners on a host with direct access to
// the three container IPs. It is intentionally not a Manager or Agent RPC.
// WithOwnership must exclude external lifecycle operations and maintenance.
type LocalTakeover struct {
	Controller        LocalFailover
	Old               *LocalFence
	Primary           Runner
	Request           contracts.HASwitchRequest
	Database          [3]netip.Addr
	Listen, Alternate netip.AddrPort
	Issuer            *WriterGrantIssuer
	RestoreCandidate  bool
	// OnCandidate receives a single-term capability outside the ownership lock.
	// It must only register the candidate, never block waiting for a failure.
	OnCandidate        func(context.Context, LocalRejoin, HandoffEvidence) error
	JoinRestrictedSeat bool // Replace the isolated clone with a non-electable Patroni member.
	Limit              int
}

// promotedGate does not bootstrap trust from a new leader. It renews only
// the confirmed successor, and every renewal challenges the original fence.
func promotedGate(proof HandoffEvidence, deleted int64, strict bool, expires time.Time, key ed25519.PublicKey, fence IsolationProbe, observe func(context.Context) (LeaderObservation, error)) (*WriterGate, error) {
	if !proof.OldWriterIsolated || proof.Current.Seat == proof.Previous.Seat || proof.Current.ValidateHandoff(proof.Previous, &proof, strict) != nil ||
		deleted <= proof.Previous.Revision || deleted >= proof.Current.Revision || len(key) != ed25519.PublicKeySize || fence == nil || observe == nil || !expires.After(time.Now()) {
		return nil, ErrOldWriter
	}
	d := PromotionDecision{candidate: ReplicaProgress{Source: proof.Previous, Seat: proof.Current.Seat}, vacancy: deleted, key: append(ed25519.PublicKey(nil), key...), probe: fence}
	return &WriterGate{previous: proof.Previous, seen: proof.Current, localSeat: proof.Current.Seat, expires: expires,
		observe: func(ctx context.Context) (LeaderObservation, error) {
			o, err := observe(ctx)
			if err != nil || o.strict != strict {
				return LeaderObservation{}, ErrLeadershipUnknown
			}
			return o, nil
		},
		proof: func(ctx context.Context, prev, current LeaderTerm) (HandoffEvidence, error) {
			if prev != proof.Previous || current != proof.Current {
				return HandoffEvidence{}, ErrLeadershipUnknown
			}
			flush, err := d.isolation(ctx, current)
			if err != nil || flush != proof.FlushLSN {
				return HandoffEvidence{}, ErrOldWriter
			}
			return proof, nil
		}}, nil
}

// Run serves A while watching its pinned lease. After confirmed vacancy it
// drains the old listener before fencing, promotes once, stages an independent
// read-only follower and reopens the same private endpoint. The caller owns
// the returned follower even if listener startup or later renewal failed.
func (t LocalTakeover) Run(ctx context.Context) (LocalRejoin, error) {
	var result LocalRejoin
	c := t.Controller
	prev := c.DCS.Previous
	w := t.Request.DCS.Workspace
	if ctx.Err() != nil || t.Old == nil || t.OnCandidate != nil && !t.RestoreCandidate || t.RestoreCandidate && !t.JoinRestrictedSeat || t.Issuer != nil && !t.Issuer.valid(t.Old.Witness()) || prev != t.Old.Previous() || prev.Seat != "A" || w.Seat != "A" ||
		c.WithOwnership == nil || !t.Listen.Addr().Is4() || !privateTCP(t.Listen) || t.Limit < 1 || t.Limit > w.MaxConnections || t.Listen.Port() == 5432 ||
		t.Request.SeedID != c.Replicas[0].request.SeedID || w.Replication != c.Replicas[0].request.DCS.Workspace.Replication ||
		t.Request.PrimaryID != c.Replicas[0].request.PrimaryID || t.Request.DCS.ID != c.Replicas[0].request.DCS.ID ||
		w.ManifestSHA256 != c.Replicas[0].request.DCS.Workspace.ManifestSHA256 {
		return result, ErrWriterIngress
	}
	for i, ip := range t.Database {
		if !ip.Is4() || !ip.IsPrivate() {
			return result, ErrWriterIngress
		}
		for _, other := range t.Database[:i] {
			if ip == other {
				return result, ErrWriterIngress
			}
		}
	}
	old, err := t.Primary.NewAgentWriterGate(t.Request, prev, t.Database[0], c.WithOwnership)
	if err != nil {
		return result, err
	}
	expected := t.Primary.member(contracts.HAPrimaryRequest{ID: t.Request.PrimaryID, SeedID: t.Request.SeedID, SystemID: t.Request.SystemID, DCS: t.Request.DCS})
	if expected.label != t.Old.member.label || expected.image != t.Old.member.image {
		return result, ErrOldWriter
	}
	old.seen = prev
	var deleted int64
	var withdraw func()
	c.Witness = t.Old.Witness()
	c.Fence = func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		if q.Previous != prev || withdraw == nil {
			return 0, nil, ErrOldWriter
		}
		if q.Current == (LeaderTerm{}) {
			withdraw()
			tr := t.Old.dcs.transport()
			defer tr.CloseIdleConnections()
			if !fenceHistory(q, func(ops []dcsOp) (int64, []dcsRead, error) { return t.Old.dcs.read(ctx, tr, ops) }) || t.Old.Stop(ctx) != nil {
				return 0, nil, ErrOldWriter
			}
		}
		flush, sig, e := t.Old.Probe(ctx, q)
		if e == nil {
			deleted = q.DeletedAt
		}
		return flush, sig, e
	}
	armed, err := c.AuthorizePatroni(ctx)
	if err != nil {
		return result, err
	}
	life, cancel := context.WithCancel(ctx)
	defer cancel()
	listen := t.bindWriters
	listener, err := listen()
	if err != nil {
		return result, ErrWriterIngress
	}
	serving, stop := context.WithCancel(life)
	drained := make(chan struct{})
	withdraw = sync.OnceFunc(func() { stop(); <-drained })
	finished := make(chan struct{})
	defer func() { withdraw(); <-finished }()
	go func() {
		defer close(finished)
		old.Run(serving)
		if serving.Err() == nil {
			cancel()
		}
	}()
	go func() {
		defer close(drained)
		listener.serve(serving, old, c.Alert, WriterTarget{prev.Scope, prev.SystemID, "A", netip.AddrPortFrom(t.Database[0], 5432)}, t.Limit)
		if serving.Err() == nil {
			cancel()
		}
	}()
	proof, err := armed.RunPatroni(life)
	if err != nil {
		return result, err
	}
	withdraw()
	if proof.Previous != prev || (proof.Current.Seat != "B" && proof.Current.Seat != "C") {
		return result, ErrReconcilePromotion
	}
	var pin ReplicaPin
	for _, p := range c.Replicas {
		if p.request.DCS.Workspace.Seat == proof.Current.Seat {
			pin = p
		}
	}
	q := pin.request
	q.Action, q.Leader, q.Target = "ready", proof.Current.Seat, proof.Current.Seat
	ip := t.Database[q.Leader[0]-'A']
	observe := func(ctx context.Context) (LeaderObservation, error) {
		return pin.runner.observePinnedLeader(ctx, q, func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
			if len(args) >= 3 && args[0] == "container" && args[1] == "exec" && args[2] != pin.container {
				return nil, ErrLeadershipUnknown
			}
			return docker(ctx, in, args...)
		}, ip)
	}
	gate, err := promotedGate(proof, deleted, w.Replication == "strict_sync", q.DCS.Trust.ExpiresAt, c.Witness, t.Old.Probe, observe)
	if err != nil {
		return result, err
	}
	checkFence := gate.proof
	guard := func(ctx context.Context, h HandoffEvidence) error {
		if h != proof {
			return ErrOldWriter
		}
		_, e := checkFence(ctx, h.Previous, h.Current)
		if e != nil {
			return e
		}
		o, e := gate.observe(ctx)
		if e != nil || o.term != h.Current || o.Ready(h.Previous, &h) != nil {
			return ErrLeadershipUnknown
		}
		return nil
	}
	err = c.WithOwnership(life, func() error {
		var e error
		result, e = pin.runner.RejoinLocal(life, q, proof, guard)
		if e == nil && t.JoinRestrictedSeat {
			e = result.JoinPatroni(life, t.Primary, t.Request, q, t.Old, proof, guard)
			if e == nil && t.RestoreCandidate {
				return result.AuthorizeReelection(life, func() bool { return guard(life, proof) == nil })
			}
		}
		return e
	})
	if err != nil {
		return result, err
	}
	if result.ContainerID == "" {
		return result, ErrRewindHandoff
	}
	if t.OnCandidate != nil {
		if err := t.OnCandidate(life, result, proof); err != nil {
			return result, err
		}
	}
	// Repeat the complete rejoin guard under ownership on every renewal.
	gate.proof = func(ctx context.Context, previous, current LeaderTerm) (HandoffEvidence, error) {
		if previous != prev || current != proof.Current {
			return HandoffEvidence{}, ErrLeadershipUnknown
		}
		started := time.Now()
		checked := false
		err := c.WithOwnership(ctx, func() error {
			if err := guard(ctx, proof); err != nil {
				return err
			}
			checked = true
			return nil
		})
		if err != nil || !checked {
			return HandoffEvidence{}, ErrLeadershipUnknown
		}
		if t.Issuer != nil && t.Issuer.renew(ctx, q, proof, started) != nil {
			return HandoffEvidence{}, ErrWriterIngress
		}
		return proof, nil
	}
	next, err := listen()
	if err != nil {
		return result, ErrWriterIngress
	}
	gateDone := make(chan struct{})
	go func() { defer close(gateDone); defer cancel(); gate.Run(life) }()
	defer func() { cancel(); <-gateDone }()
	err = next.serve(life, gate, c.Alert, WriterTarget{prev.Scope, prev.SystemID, q.Leader, netip.AddrPortFrom(ip, 5432)}, t.Limit)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if life.Err() != nil {
		return result, ErrLeadershipUnknown
	}
	return result, err
}

// LocalTakeoverPlan binds the three seats in A/B/C order. Only a local
// supervisor holding the workspace locks may prepare this experiment.
type LocalTakeoverPlan struct {
	Runners           [3]Runner
	Requests          [3]contracts.HASwitchRequest
	Database          [3]netip.Addr
	Listen, Alternate netip.AddrPort
	Issuer            *WriterGrantIssuer
	RestoreCandidate  bool
	// OnCandidate receives a single-term capability outside the ownership lock.
	// It must only register the candidate, never block waiting for a failure.
	OnCandidate        func(context.Context, LocalRejoin, HandoffEvidence) error
	JoinRestrictedSeat bool // Replace the isolated clone with a non-electable Patroni member.
	Limit              int
	DCS                EtcdVacancyObserver
	WithOwnership      WriterPinCheck
	Alert              func(error)
}

// Run pins all three live members under one lock before arming the election.
// The private key stays in memory and never enters a request or a container.
func (p LocalTakeoverPlan) Run(ctx context.Context, signer ed25519.PrivateKey) (LocalRejoin, error) {
	if p.WithOwnership == nil || p.Alert == nil || !p.DCS.valid() || p.DCS.Previous.Seat != "A" || len(signer) != ed25519.PrivateKeySize || ctx.Err() != nil {
		return LocalRejoin{}, ErrLeadershipUnknown
	}
	t := LocalTakeover{Primary: p.Runners[0], Request: p.Requests[0], Database: p.Database, Listen: p.Listen, Alternate: p.Alternate, Issuer: p.Issuer, RestoreCandidate: p.RestoreCandidate, OnCandidate: p.OnCandidate, JoinRestrictedSeat: p.JoinRestrictedSeat, Limit: p.Limit,
		Controller: LocalFailover{DCS: p.DCS, WithOwnership: p.WithOwnership, Alert: p.Alert}}
	for i, q := range p.Requests {
		if q.DCS.Workspace.Seat != string("ABC"[i]) || q.Leader != "A" || q.Target != "A" || q.SystemID != p.DCS.Previous.SystemID || q.DCS.Workspace.Scope != p.DCS.Previous.Scope || !q.ValidAt(time.Now()) || i == 0 && q.Action != "ready" || i != 0 && q.Action != "inspect" {
			return LocalRejoin{}, ErrCandidate
		}
	}
	err := p.WithOwnership(ctx, func() error {
		var e error
		t.Old, e = t.Primary.PinLocalFence(ctx, t.Request, p.DCS, signer)
		if e != nil {
			return e
		}
		for i := range t.Controller.Replicas {
			t.Controller.Replicas[i], e = p.Runners[i+1].PinReplica(ctx, p.Requests[i+1], p.DCS.Previous)
			if e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		return LocalRejoin{}, err
	}
	return t.Run(ctx)
}
