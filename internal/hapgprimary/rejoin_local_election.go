package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// AuthorizeReelection is opt-in under the local ownership lock. It pins the
// new volume, boot and lease as a candidate for one specific leader term.
// This does not lift Patroni's veto. Only a subsequent independently fenced
// vacancy, two observations and an etcd reservation can do that.
func (c *LocalRejoin) AuthorizeReelection(ctx context.Context, guard func() bool) error {
	if c == nil || c.joined == nil || guard == nil || ctx.Err() != nil {
		return ErrCandidate
	}
	s := c.joined
	if s.candidate != nil || s.original == nil || s.lease <= 0 || s.boot <= 0 || s.minReplay == 0 || s.created <= s.revision || s.revision != c.pin.Leader.Revision || c.pin.Seat != "A" || c.pin.Leader.Seat == "A" || !c.pin.Leader.valid() || !s.request.ValidAt(time.Now()) || s.request.DCS.Workspace.Seat != "A" || s.request.SystemID != c.pin.Leader.SystemID || s.request.DCS.Workspace.Scope != c.pin.Leader.Scope {
		return ErrCandidate
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	if !guard() || !s.originalStopped(ctx, c.pin.Leader) || c.Verify(ctx, guard) != nil || ctx.Err() != nil {
		return ErrOldWriter
	}
	q := s.request
	q.Action, q.Leader, q.Target = "inspect", c.pin.Leader.Seat, c.pin.Leader.Seat
	if !q.ValidAt(time.Now()) {
		return ErrCandidate
	}
	s.candidate = &ReplicaPin{request: q, previous: c.pin.Leader, container: c.ContainerID, boot: s.boot, replay: s.minReplay}
	return nil
}

// The former A container must stay isolated even after the following term
// loses its lease, when a challenge against a live successor no longer fits.
func (s *localSeat) originalStopped(ctx context.Context, term LeaderTerm) bool {
	f := s.original
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.successor != term || f.finished == "" || f.flush == 0 || !time.Now().Before(f.expires) || !dockerLocal(ctx, docker) {
		return false
	}
	state, err := f.state(ctx, docker)
	if err != nil || state.Running {
		return false
	}
	lsn, err := f.offline(ctx, docker)
	return err == nil && lsn == f.flush && ctx.Err() == nil
}

func (c LocalRejoin) resample(ctx context.Context) (ReplicaPin, error) {
	s := c.joined
	p := *s.candidate
	t := p.previous
	if !p.request.ValidAt(time.Now()) || c.ContainerID != p.container || c.pin != c.Standby || c.node.label != c.pin.Binding || c.pin.Leader != t || c.node.owner != localRejoinOwner || s.boot != p.boot || !s.member(ctx, true) {
		return ReplicaPin{}, ErrCandidate
	}
	id, err := c.node.runningID(ctx, docker)
	if err != nil || id != p.container {
		return ReplicaPin{}, ErrCandidate
	}
	raw, err := docker(ctx, nil, "container", "exec", id, "python3", "-c", replicaScript+"\n"+rejoinedTags, t.SystemID, "pg-a", t.Scope, "pg-"+strings.ToLower(t.Seat), fmt.Sprint(t.Timeline), fmt.Sprint(t.Cluster), fmt.Sprint(t.Revision), fmt.Sprint(t.Lease), "sample")
	var row struct {
		Started     int64
		Replay      uint64
		Eligible    bool
		SyncAllowed bool `json:"sync_allowed"`
	}
	if err != nil || len(raw) > 256 || json.Unmarshal(raw, &row) != nil || row.Started != p.boot || row.Replay < p.replay || row.Replay < s.minReplay || row.Eligible || !row.SyncAllowed || !s.member(ctx, true) || ctx.Err() != nil {
		return ReplicaPin{}, ErrCandidate
	}
	p.replay = row.Replay
	return p, nil
}

const rejoinedTags = `
require(cfg["postgresql"]["pre_promote"]=="/bin/false")
require(cfg["tags"]=={"nofailover":True,"noloadbalance":True})
require(eligible is False and sync_allowed is True)
`

// RunReelection uses the restored A and the other pinned standby. The
// caller supplies a fresh independent fence for the current B/C leader.
// Keep the original A stopped. Never reuse its old container for observation.
func (c LocalRejoin) RunReelection(ctx context.Context, ctrl LocalFailover, peer ReplicaPin) (HandoffEvidence, error) {
	var zero HandoffEvidence
	s := c.joined
	if s == nil || s.original == nil || s.candidate == nil || ctrl.patroni != nil || ctrl.ClaimAndPromote != nil || ctrl.Alert == nil || ctrl.WithOwnership == nil || ctrl.Fence == nil || len(ctrl.Witness) != ed25519.PublicKeySize || !ctrl.DCS.valid() || ctx.Err() != nil {
		return zero, ErrCandidate
	}
	a := *s.candidate
	term := a.previous
	if term != c.pin.Leader || term.Seat == "A" || peer.previous != term || peer.eligible || peer.request.DCS.Workspace.Seat == term.Seat || !dockerID.MatchString(peer.container) || !peer.request.ValidAt(time.Now()) || !a.request.ValidAt(time.Now()) {
		return zero, ErrCandidate
	}
	dcs, err := ctrl.DCS.WithReplicas(a, peer)
	if err != nil {
		return zero, err
	}
	strict := dcs.StrictSync
	sample := func(ctx context.Context) ([2]ReplicaPin, error) {
		var pins [2]ReplicaPin
		x, e := c.resample(ctx)
		if e != nil {
			return pins, e
		}
		y, e := peer.lockedReplica(ctx, false)
		if e != nil {
			return pins, e
		}
		return [2]ReplicaPin{x, y}, nil
	}
	dcs.Sample = func(ctx context.Context) ([2]ReplicaProgress, error) {
		pins, e := sample(ctx)
		if e != nil {
			return [2]ReplicaProgress{}, e
		}
		out := [2]ReplicaProgress{pins[0].progress(), pins[1].progress()}
		out[0].Eligible, out[1].Eligible = true, true
		return out, nil
	}
	policy := FailoverPolicy{Previous: term, Replication: a.request.DCS.Workspace.Replication, Witness: append(ed25519.PublicKey(nil), ctrl.Witness...), Observe: dcs.Observe, Fence: func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		if q.Previous != term || !s.originalStopped(ctx, term) {
			return 0, nil, ErrOldWriter
		}
		return ctrl.Fence(ctx, q)
	}}
	ctrl.ClaimAndPromote = func(ctx context.Context, q PromotionClaim) error {
		pins, e := sample(ctx)
		if e != nil || !s.originalStopped(ctx, term) {
			return ErrCandidate
		}
		for _, p := range pins {
			if p.request.DCS.Workspace.Seat == q.Candidate.Seat {
				if q.Candidate.Seat == "A" {
					return p.promoteCandidate(ctx, q, docker, s)
				}
				return p.promoteCandidate(ctx, q, docker, nil)
			}
		}
		return ErrCandidate
	}
	observe := func(ctx context.Context, seat string) (LeaderObservation, error) {
		if seat == "A" {
			return c.observeReplacement(ctx, strict)
		}
		if seat != peer.request.DCS.Workspace.Seat {
			return LeaderObservation{}, ErrCandidate
		}
		q := peer.request
		q.Action, q.Leader, q.Target = "ready", seat, seat
		return peer.runner.observeLeader(ctx, q, func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
			if len(args) >= 3 && args[0] == "container" && args[1] == "exec" && args[2] != peer.container {
				return nil, ErrLeadershipUnknown
			}
			return docker(ctx, in, args...)
		})
	}
	return ctrl.watch(ctx, policy, dcs.vacant, dcs.reserve, observe, time.Second)
}

func (c LocalRejoin) observeReplacement(ctx context.Context, strict bool) (LeaderObservation, error) {
	start := time.Now()
	id, err := c.node.runningID(ctx, docker)
	if err != nil || id != c.joined.candidate.container || id != c.ContainerID {
		return LeaderObservation{}, ErrLeadershipUnknown
	}
	t := c.pin.Leader
	policy := "async"
	if strict {
		policy = "strict_sync"
	}
	raw, err := docker(ctx, nil, "container", "exec", id, "python3", "-c", restScript+"\n"+leadershipBody, t.SystemID, "pg-a", t.Scope, policy)
	var result struct {
		Cluster         uint64
		Revision, Lease int64
		Timeline        uint32
	}
	if err != nil || len(raw) > 512 || json.Unmarshal(raw, &result) != nil || result.Cluster != t.Cluster || ctx.Err() != nil {
		return LeaderObservation{}, ErrLeadershipUnknown
	}
	t.Seat, t.Revision, t.Lease, t.Timeline = "A", result.Revision, result.Lease, result.Timeline
	if !t.valid() {
		return LeaderObservation{}, ErrLeadershipUnknown
	}
	return LeaderObservation{term: t, started: start, strict: strict}, nil
}
