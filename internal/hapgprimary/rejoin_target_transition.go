package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// TargetReceipt is an authenticated local journal entry, never a sampler RPC.
// Live identity and authority must still be proved after each restart.
type TargetReceipt struct {
	Standby              CleanStandby
	ContainerID          string
	Boot, Lease, Created int64
	Replay               uint64
}

func (a TargetReceipt) ValidFor(q contracts.HASwitchRequest) bool {
	w := q.DCS.Workspace
	t := a.Standby.Leader
	return t.valid() && (w.Seat == "A" || w.Seat == "B" || w.Seat == "C") && t.Seat != w.Seat && t.Scope == w.Scope && t.SystemID == q.SystemID &&
		a.Boot > 0 && a.Lease > 0 && a.Lease != t.Lease && a.Created > t.Revision && a.Replay > 0 &&
		dockerID.MatchString(a.ContainerID) && importedSeat(a.Standby, HandoffEvidence{Previous: LeaderTerm{Seat: w.Seat}, Current: t})
}

func (a TargetReceipt) replacementMember(r Runner, q contracts.HASwitchRequest) member {
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	m.name += "-replacement"
	m.owner, m.label = localRejoinOwner, a.Standby.Binding
	m.mounts = append([]mount{{"volume", a.Standby.Volume, "/var/lib/postgresql/data", false}}, m.mounts[2:]...)
	m.args = []string{"-euc", seatStart + startScript, "member", q.SystemID}
	return m
}

func (c LocalRejoin) TargetReceipt() (TargetReceipt, error) {
	s := c.joined
	if s == nil || s.target == nil || c.Standby != c.pin || !c.InRecovery || !c.ReadOnly || !c.Streaming || !c.TLS || c.Flush == 0 || c.Replay < c.Flush || c.Replay != s.minReplay || s.target.term != c.pin.Leader || s.target.previous.Seat != c.pin.Seat || s.revision != c.pin.Leader.Revision || c.node.owner != localRejoinOwner || c.node.label != c.pin.Binding {
		return TargetReceipt{}, ErrCandidate
	}
	a := TargetReceipt{c.pin, c.ContainerID, s.boot, s.lease, s.created, s.minReplay}
	if !a.ValidFor(s.request) {
		return TargetReceipt{}, ErrCandidate
	}
	return a, nil
}

func (t RejoinTarget) ResumeTarget(ctx context.Context, h HandoffEvidence, a TargetReceipt) (LocalRejoin, error) {
	var zero LocalRejoin
	if !t.valid(h) || !a.ValidFor(t.Request) || a.Standby.Leader != h.Current || a.Replay < t.MinReplay || ctx.Err() != nil {
		return zero, ErrCandidate
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	s := t.seat(h)
	s.boot, s.lease, s.created, s.minReplay = a.Boot, a.Lease, a.Created, a.Replay
	c := LocalRejoin{node: a.replacementMember(t.Runner, t.Request), ContainerID: a.ContainerID, joined: s, pin: a.Standby}
	c.Standby = a.Standby
	if c.Verify(ctx, func() bool { return t.Guard(ctx, h) == nil }) != nil || ctx.Err() != nil {
		return zero, ErrCandidate
	}
	return c, nil
}

// AuthorizeTarget keeps the pre_promote veto and both disallow tags. Only
// an independently fenced vacancy and a new reservation may lift the veto.
func (c *LocalRejoin) AuthorizeTarget(ctx context.Context, t RejoinTarget, h HandoffEvidence, next contracts.HASwitchRequest) (ReplicaPin, error) {
	wanted := t.Request
	wanted.Action, wanted.ID, wanted.Epoch = "inspect", next.ID, next.Epoch
	if c == nil || !reflect.DeepEqual(wanted, next) || !next.ValidAt(time.Now()) || next.Epoch < t.Request.Epoch || t.CheckEligibility(ctx, h, c) != nil || ctx.Err() != nil {
		return ReplicaPin{}, ErrCandidate
	}
	a, e := c.TargetReceipt()
	if e != nil {
		return ReplicaPin{}, e
	}
	d := t.DCS
	d.Previous = h.Current
	return t.Runner.PinTarget(ctx, next, h.Current, a, d)
}

// PinTarget is only for a receipt already authorized and retained locally.
// Require the same leader on both sides of the initial streaming sample.
func (r Runner) PinTarget(ctx context.Context, q contracts.HASwitchRequest, prev LeaderTerm, a TargetReceipt, d EtcdVacancyObserver) (ReplicaPin, error) {
	if prev != a.Standby.Leader {
		return ReplicaPin{}, ErrCandidate
	}
	return r.pinTarget(ctx, q, prev, a, d, nil)
}

// A historical grant proves continuity only. Keep the original volume,
// registration and postmaster immutable throughout later leader terms.
type targetTransition struct {
	receipt TargetReceipt
	current LeaderTerm
	replay  uint64
}

func (a TargetReceipt) following(q contracts.HASwitchRequest, prev LeaderTerm, history []WriterGrant, key ed25519.PublicKey) (*targetTransition, error) {
	now := time.Now()
	w := q.DCS.Workspace
	if !a.ValidFor(q) || !q.ValidAt(now) || q.Action != "inspect" || q.Leader != prev.Seat || len(history) == 0 {
		return nil, ErrCandidate
	}
	t := &targetTransition{a, a.Standby.Leader, a.Replay}
	for _, g := range history {
		h := g.Proof
		if h.Previous != t.current || h.Current.Seat == w.Seat || h.Current.Lease == a.Lease || h.Current.Revision <= a.Created ||
			g.Manifest != w.ManifestSHA256 || g.Generation != w.Generation || g.Strict != (w.Replication == "strict_sync") ||
			g.IssuedAt.After(now) || g.Verify(key, g.IssuedAt) != nil || h.ReplayLSN < t.replay {
			return nil, ErrCandidate
		}
		t.current, t.replay = h.Current, h.ReplayLSN
	}
	if t.current != prev {
		return nil, ErrCandidate
	}
	return t, nil
}

// ValidateFollowing checks a signed chain for offline enrollment. It grants
// neither promotion rights nor a live sample.
func (a TargetReceipt) ValidateFollowing(q contracts.HASwitchRequest, prev LeaderTerm, history []WriterGrant, key ed25519.PublicKey) error {
	_, err := a.following(q, prev, history, key)
	return err
}

func (r Runner) PinFollowingTarget(ctx context.Context, q contracts.HASwitchRequest, prev LeaderTerm, a TargetReceipt, d EtcdVacancyObserver, history []WriterGrant, key ed25519.PublicKey) (ReplicaPin, error) {
	t, err := a.following(q, prev, history, key)
	if err != nil {
		return ReplicaPin{}, err
	}
	return r.pinTarget(ctx, q, prev, a, d, t)
}

func (p ReplicaPin) matchesTarget(a TargetReceipt) bool {
	if p.following == nil {
		return p.previous == a.Standby.Leader && p.replay >= a.Replay
	}
	return p.following.receipt == a && p.following.current == p.previous && p.replay >= p.following.replay
}

func (r Runner) pinTarget(ctx context.Context, q contracts.HASwitchRequest, prev LeaderTerm, a TargetReceipt, d EtcdVacancyObserver, t *targetTransition) (ReplicaPin, error) {
	if !d.valid() || d.Previous != prev || !a.ValidFor(q) || !q.ValidAt(time.Now()) || q.Action != "inspect" || prev.Seat != q.Leader || !digest.MatchString(r.Image) || (r.Replacement != nil && *r.Replacement != a) {
		return ReplicaPin{}, ErrCandidate
	}
	d.StrictSync = q.DCS.Workspace.Replication == "strict_sync"
	r.Replacement = &a
	p := ReplicaPin{runner: r, request: q, previous: prev, boot: a.Boot, container: a.ContainerID, replay: a.Replay, replacementDCS: &d, following: t}
	if t != nil {
		p.replay = t.replay
	}
	return p.sampleTarget(ctx, true)
}

// During a vacancy the leader key is necessarily missing. Never relax the
// replacement's own incarnation, lease or restricted-tag checks in this case.
func (a TargetReceipt) memberRow(row dcsRead, timeline uint32) bool {
	if row.More || row.Count != 1 || len(row.KVs) != 1 {
		return false
	}
	kv := row.KVs[0]
	var value struct {
		Role, State string
		Timeline    uint32
		Tags        struct {
			Nofailover, Noloadbalance, Nosync bool
			Priority                          *int `json:"failover_priority"`
		}
	}
	if kv.Created != a.Created || kv.Lease != a.Lease || json.Unmarshal(kv.Value, &value) != nil {
		return false
	}
	return value.Role == "replica" && (value.State == "running" || value.State == "streaming" || value.State == "in archive recovery") && value.Timeline == timeline && value.Tags.Nofailover && value.Tags.Noloadbalance && !value.Tags.Nosync && value.Tags.Priority == nil
}

func (p ReplicaPin) sampleTarget(ctx context.Context, initial bool) (ReplicaPin, error) {
	var zero ReplicaPin
	a, d := p.runner.Replacement, p.replacementDCS
	if a == nil || d == nil || !a.ValidFor(p.request) || !p.request.ValidAt(time.Now()) || d.Previous != p.previous || !p.matchesTarget(*a) || p.container != a.ContainerID || p.boot != a.Boot || p.eligible || ctx.Err() != nil {
		return zero, ErrCandidate
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	m := a.replacementMember(p.runner, p.request)
	tr := d.transport()
	defer tr.CloseIdleConnections()
	valid := func() bool {
		_, rows, e := d.read(ctx, tr, []dcsOp{{dcsRange{Key: []byte("/service/" + p.previous.Scope + "/members/" + m.alias)}}})
		return e == nil && len(rows) == 1 && a.memberRow(rows[0], p.previous.Timeline)
	}
	if !valid() {
		return zero, ErrCandidate
	}
	id, e := m.runningID(ctx, docker)
	if e != nil || id != p.container {
		return zero, ErrCandidate
	}
	t := p.previous
	mode := "sample"
	if initial {
		mode = "pin"
	}
	raw, e := docker(ctx, nil, "container", "exec", id, "python3", "-c", replicaScript+"\n"+rejoinedTags+"\n"+targetTags, t.SystemID, m.alias, t.Scope, "pg-"+strings.ToLower(t.Seat), fmt.Sprint(t.Timeline), fmt.Sprint(t.Cluster), fmt.Sprint(t.Revision), fmt.Sprint(t.Lease), mode)
	var row struct {
		Started     int64
		Replay      uint64
		Eligible    *bool
		SyncAllowed bool `json:"sync_allowed"`
	}
	if e != nil || len(raw) > 256 || json.Unmarshal(raw, &row) != nil || row.Started != p.boot || row.Replay < p.replay || row.Eligible == nil || *row.Eligible || !row.SyncAllowed || !valid() || ctx.Err() != nil {
		return zero, ErrCandidate
	}
	p.replay = row.Replay
	return p, nil
}

const targetTags = `
visible=json.loads(rest("/patroni")).get("tags",{})
require(visible.get("nofailover") is True and visible.get("noloadbalance") is True and not visible.get("nosync") and "failover_priority" not in visible)
`
