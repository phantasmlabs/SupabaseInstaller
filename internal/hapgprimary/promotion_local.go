package hapgprimary

import (
	"context"
	"crypto/ed25519"
	_ "embed"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

//go:embed promotion_local.py
var localPromotion string

//go:embed promotion_local_guard.py
var localGuard string

// AuthorizePatroni explicitly arms the two default, manually locked lab
// standbys for one previously authenticated A term. This makes no tag changes.
// Keep the returned capability local and call RunPatroni on that exact value.
func (c LocalFailover) AuthorizePatroni(ctx context.Context) (LocalFailover, error) {
	var zero LocalFailover
	a, b := c.Replicas[0], c.Replicas[1]
	o, err := c.DCS.WithReplicas(a, b)
	if err != nil || !o.valid() || o.Previous.Seat != "A" || c.WithOwnership == nil || c.Fence == nil || len(c.Witness) != ed25519.PublicKeySize || c.ClaimAndPromote != nil || c.Alert == nil || c.patroni != nil {
		return zero, ErrLeadershipUnknown
	}
	c.Witness = append(ed25519.PublicKey(nil), c.Witness...)
	armed := false
	err = c.WithOwnership(ctx, func() error {
		for i, p := range c.Replicas {
			if p.eligible || p.boot <= 0 || !dockerID.MatchString(p.container) {
				return ErrCandidate
			}
			next, e := p.lockedReplica(ctx, true)
			if e != nil || next.boot != p.boot || next.container != p.container || next.replay < p.replay {
				return ErrCandidate
			}
			c.Replicas[i] = next
		}
		empty, e := o.vacant(ctx)
		if e != nil || empty {
			return ErrLeadershipUnknown
		}
		armed = true
		return nil
	})
	if err != nil || !armed || ctx.Err() != nil {
		return zero, ErrLeadershipUnknown
	}
	// Do not accept a replacement fence or driver after authorization.
	return LocalFailover{patroni: &c}, nil
}

// The operator may authorize only the exact default lab tag set. A paused,
// manually excluded, already eligible or differently configured replica is
// never converted into a candidate. Ordinary ReplicaPin.Sample stays strict.
func (p ReplicaPin) lockedReplica(ctx context.Context, pin bool) (ReplicaPin, error) {
	if p.runner.Replacement != nil {
		return p.sampleTarget(ctx, pin)
	}
	old := &p
	if pin {
		old = nil
	}
	next, err := p.runner.probeReplica(ctx, p.request, p.previous, old, func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
		if len(args) > 1 && args[0] == "container" && args[1] == "exec" {
			if len(args) < 6 || args[2] != p.container || args[5] != replicaScript {
				return nil, ErrCandidate
			}
			args[5] += "\n" + lockedTags
		}
		return docker(ctx, in, args...)
	})
	if err != nil || next.eligible {
		return ReplicaPin{}, ErrCandidate
	}
	return next, nil
}

const lockedTags = `
if alias == "pg-a":
    require(cfg["tags"] == {"nofailover":True,"noloadbalance":False,"nosync":False})
else:
    require(cfg.get("tags", {}) in ({"nofailover":True,"noloadbalance":True},
                                   {"nofailover":True,"noloadbalance":True,"nosync":False}))
require("pre_promote" not in cfg["postgresql"])
require(eligible is False and sync_allowed is True)
visible=json.loads(rest("/patroni")).get("tags",{})
require(visible.get("nofailover") is True and not visible.get("nosync") and "failover_priority" not in visible)
`

// RunPatroni is lab-only. Patroni competes for the native leader lease.
// Its pre_promote hook must validate the one-shot grant after winning it.
func (c LocalFailover) RunPatroni(ctx context.Context) (HandoffEvidence, error) {
	if c.patroni == nil {
		return HandoffEvidence{}, ErrLeadershipUnknown
	}
	c = *c.patroni
	dcs, err := c.DCS.WithReplicas(c.Replicas[0], c.Replicas[1])
	if err != nil {
		return HandoffEvidence{}, err
	}
	dcs.Sample = func(ctx context.Context) ([2]ReplicaProgress, error) {
		var out [2]ReplicaProgress
		for i, p := range c.Replicas {
			next, err := p.lockedReplica(ctx, false)
			if err != nil {
				return [2]ReplicaProgress{}, err
			}
			out[i] = next.progress()
			out[i].Eligible = true
		}
		return out, nil
	}
	c.ClaimAndPromote = func(ctx context.Context, q PromotionClaim) error {
		for _, p := range c.Replicas {
			if p.request.DCS.Workspace.Seat != q.Candidate.Seat {
				continue
			}
			next, err := p.lockedReplica(ctx, false)
			if err != nil || next.replay != q.Candidate.ReplayLSN {
				return ErrCandidate
			}
			return next.promoteLocked(ctx, q, docker)
		}
		return ErrCandidate
	}
	return c.runBound(ctx, dcs)
}

func (p ReplicaPin) promoteLocked(ctx context.Context, q PromotionClaim, run command) error {
	if p.previous.Seat != "A" {
		return ErrCandidate
	}
	return p.promoteCandidate(ctx, q, run, nil)
}

// A replacement retains its veto until the same atomic reload that
// installs the new term's one-shot hook. No intermediate unlocked state.
func (p ReplicaPin) promoteCandidate(ctx context.Context, q PromotionClaim, run command, replacement *localSeat) error {
	return p.promoteBound(ctx, q, run, replacement, managedMembership{})
}

func (p ReplicaPin) promoteBound(ctx context.Context, q PromotionClaim, run command, replacement *localSeat, member managedMembership) error {
	rejoined := replacement != nil
	managed := member != (managedMembership{})
	lease, created := member.lease, member.created
	if managed && (rejoined || lease <= 0 || created <= 0 || created >= q.DeletedAt) {
		return ErrCandidate
	}
	joinedRevision := p.previous.Revision
	if a := p.runner.Replacement; a != nil {
		joinedRevision = a.Standby.Leader.Revision
		if !rejoined || !a.ValidFor(p.request) || p.container != a.ContainerID || !p.matchesTarget(*a) || replacement.lease != a.Lease || replacement.created != a.Created || p.boot != a.Boot {
			return ErrCandidate
		}
	}
	if rejoined {
		if replacement.candidate == nil || replacement.candidate.container != p.container || replacement.candidate.previous != p.previous || replacement.boot != p.boot || replacement.revision != joinedRevision || replacement.lease <= 0 || replacement.created <= replacement.revision || replacement.created >= q.DeletedAt {
			return ErrCandidate
		}
		lease, created = replacement.lease, replacement.created
	}
	deadline, ok := ctx.Deadline()
	expected := p.progress()
	expected.Eligible = true
	expected.Synchronous = q.Candidate.Synchronous
	if !ok || ctx.Err() != nil || time.Until(deadline) > leaderLifetime || !dockerID.MatchString(p.container) || !dcsScope.MatchString(p.previous.Scope) ||
		p.previous.Seat == expected.Seat || !p.previous.valid() || p.boot <= 0 || p.replay == 0 || p.eligible || ((managed || rejoined && p.runner.Replacement == nil) && expected.Seat != "A") || (!rejoined && !managed && expected.Seat != "B" && expected.Seat != "C") ||
		q.Candidate != expected || q.DeletedAt <= p.previous.Revision || q.ReadRevision <= q.DeletedAt || p.request.DCS.Workspace.Replication == "strict_sync" && !expected.Synchronous {
		return ErrCandidate
	}
	// Only public metadata is supplied. Credentials remain in the pinned
	// container's tmpfs. The hook uses its own mTLS connection to etcd.
	raw, _ := json.Marshal(map[string]any{"rejoined": rejoined, "joined_revision": joinedRevision, "managed": managed, "member_lease": lease, "member_created": created, "seat": expected.Seat, "previous": p.previous.Revision, "deleted": q.DeletedAt, "reserved": q.ReadRevision, "cluster": p.previous.Cluster, "scope": p.previous.Scope, "system": p.previous.SystemID, "timeline": p.previous.Timeline, "boot": p.boot, "lsn": p.replay, "strict": p.request.DCS.Workspace.Replication == "strict_sync", "until": deadline.UnixNano()})
	script := restScript + "\n" + quorumBody + "\nREPLICA_QUERY=" + strconv.Quote(replicaQuery) + "\nGUARD=" + strconv.Quote(localGuard) + "\n" + localPromotion
	out, err := run(ctx, nil, "container", "exec", p.container, "python3", "-c", script, string(raw), "pg-"+strings.ToLower(expected.Seat))
	if err != nil || ctx.Err() != nil || string(out) != "promoted\n" {
		return ErrReconcilePromotion
	}
	return nil
}
