package hapgprimary

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

//go:embed quorum.py
var quorumBody string

//go:embed leadership.py
var leaderCheck string

var leadershipBody = quorumBody + leaderCheck

// LeaderTerm binds a particular acquisition of Patroni's lease to the SQL
// timeline. A restarted etcd cluster must be enrolled separately.
type LeaderTerm struct {
	Scope, SystemID, Seat string
	Cluster               uint64
	Revision, Lease       int64
	Timeline              uint32
}

func (t LeaderTerm) valid() bool {
	return t.Scope != "" && contracts.ValidPGSystemID(t.SystemID) && (t.Seat == "A" || t.Seat == "B" || t.Seat == "C") && t.Cluster != 0 && t.Revision > 0 && t.Lease != 0 && t.Timeline > 0
}

// HandoffEvidence must come from a trusted local fencing and replication
// observer, never an admission request. A lost lease alone is not isolation.
// The previous writer flush and candidate replay positions are sampled on
// the same timeline before promotion. Zero means no measurement.
type HandoffEvidence struct {
	Previous, Current              LeaderTerm
	OldWriterIsolated, Synchronous bool
	ReplayTimeline                 uint32
	FlushLSN, ReplayLSN            uint64
}

const leaderLifetime = 10 * time.Second

type LeaderObservation struct {
	term    LeaderTerm
	started time.Time
	strict  bool
}

func (o LeaderObservation) Term() LeaderTerm { return o.term }

var (
	ErrLeadershipUnknown = errors.New("leadership or quorum unconfirmed")
	ErrOldWriter         = errors.New("previous writer isolation unconfirmed")
	ErrCandidate         = errors.New("candidate replay unconfirmed")
)

// Ready is a short-lived gate, not an election or a durable authorization.
// The previous term is the last independently trusted writer, never inferred
// from this observation. Bootstrap must pin its first term separately.
func (o LeaderObservation) Ready(previous LeaderTerm, proof *HandoffEvidence) error {
	return o.ready(previous, proof, time.Now())
}

func (o LeaderObservation) ready(previous LeaderTerm, proof *HandoffEvidence, now time.Time) error {
	t := o.term
	age := now.Sub(o.started)
	if age < 0 || age >= leaderLifetime {
		return ErrLeadershipUnknown
	}
	return t.ValidateHandoff(previous, proof, o.strict)
}

// ValidateHandoff checks static term and replay invariants only. It cannot
// establish live leadership or authenticate the source of isolation evidence.
func (t LeaderTerm) ValidateHandoff(previous LeaderTerm, proof *HandoffEvidence, strict bool) error {
	if !t.valid() || !previous.valid() || previous.SystemID != t.SystemID || previous.Scope != t.Scope || previous.Cluster != t.Cluster {
		return ErrLeadershipUnknown
	}
	if previous == t {
		return nil
	}
	if previous.Revision >= t.Revision || previous.Timeline >= t.Timeline || previous.Lease == t.Lease {
		return ErrLeadershipUnknown
	}
	if proof == nil || proof.Previous != previous || proof.Current != t || !proof.OldWriterIsolated {
		return ErrOldWriter
	}
	if proof.ReplayTimeline != previous.Timeline || proof.ReplayLSN == 0 || proof.FlushLSN == 0 ||
		proof.ReplayLSN < proof.FlushLSN && proof.FlushLSN-proof.ReplayLSN > haconfig.MaxFailoverLagBytes ||
		strict && (!proof.Synchronous || proof.ReplayLSN < proof.FlushLSN) {
		return ErrCandidate
	}
	return nil
}

// ObserveLeader is read-only. It uses the same container identity checks as
// planned switch operations, but never requires an unreachable replica.
func (r Runner) ObserveLeader(ctx context.Context, q contracts.HASwitchRequest) (LeaderObservation, error) {
	return r.observeLeader(ctx, q, docker)
}

func (r Runner) observeLeader(ctx context.Context, q contracts.HASwitchRequest, run command) (LeaderObservation, error) {
	return r.observePinnedLeader(ctx, q, run, netip.Addr{})
}

func (r Runner) observePinnedLeader(ctx context.Context, q contracts.HASwitchRequest, run command, address netip.Addr) (LeaderObservation, error) {
	return r.observeMembership(ctx, q, run, address, false)
}

// CheckRecoveredWriter is a read-only barrier before retiring grant renewals.
// An authenticated grant alone cannot prove the two replicas have returned.
func (r Runner) CheckRecoveredWriter(ctx context.Context, q contracts.HASwitchRequest, address netip.Addr, expected LeaderTerm) error {
	if !address.Is4() || !address.IsPrivate() {
		return ErrLeadershipUnknown
	}
	o, err := r.observeMembership(ctx, q, docker, address, true)
	if err != nil || o.Term() != expected || o.Ready(expected, nil) != nil {
		return ErrLeadershipUnknown
	}
	return nil
}

func (r Runner) observeMembership(ctx context.Context, q contracts.HASwitchRequest, run command, address netip.Addr, recovered bool) (LeaderObservation, error) {
	var empty LeaderObservation
	start := time.Now()
	w := q.DCS.Workspace
	if ctx.Err() != nil || q.Action != "ready" || q.Leader != w.Seat || !q.ValidAt(start) || !digest.MatchString(r.Image) || !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") {
		return empty, ErrLeadershipUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	if w.Seat != "A" {
		m.asStandby(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	}
	if a := r.Replacement; a != nil {
		if !a.ValidFor(q) {
			return empty, ErrLeadershipUnknown
		}
		m = a.replacementMember(r, q)
	}
	id, err := m.runningID(ctx, run)
	if err != nil || r.Replacement != nil && id != r.Replacement.ContainerID {
		return empty, ErrLeadershipUnknown
	}
	args := []string{"container", "exec", id, "python3", "-c", restScript + "\n" + leadershipBody, q.SystemID, m.alias, w.Scope, w.Replication}
	if recovered {
		args = append(args, "recovered")
	} else if r.Replacement != nil {
		args = append(args, "live")
	}
	if a := r.Replacement; a != nil {
		args = append(args, strconv.FormatInt(a.Boot, 10))
	}
	raw, err := run(ctx, nil, args...)
	var result struct {
		Cluster         uint64
		Revision, Lease int64
		Timeline        uint32
	}
	if err != nil || ctx.Err() != nil || len(raw) > 512 || json.Unmarshal(raw, &result) != nil {
		return empty, ErrLeadershipUnknown
	}
	term := LeaderTerm{Scope: w.Scope, SystemID: q.SystemID, Seat: w.Seat, Cluster: result.Cluster, Revision: result.Revision, Lease: result.Lease, Timeline: result.Timeline}
	if !term.valid() || address.IsValid() && !m.matchesWriterIP(ctx, run, id, address) {
		return empty, ErrLeadershipUnknown
	}
	return LeaderObservation{term: term, started: start, strict: w.Replication == "strict_sync"}, nil
}
