package hapgprimary

import (
	"context"
	_ "embed"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

//go:embed failover_replica.sql
var replicaQuery string

//go:embed failover_replica.py
var replicaBody string

var replicaScript = restScript + "\n" + quorumBody + "\nREPLICA_QUERY = " + strconv.Quote(replicaQuery) + "\n" + replicaBody

// ReplicaPin is an in-memory local receipt obtained while the previous writer
// was still serving. Never reconstruct it from an election request.
type ReplicaPin struct {
	runner         Runner
	request        contracts.HASwitchRequest
	previous       LeaderTerm
	container      string
	boot           int64
	replay         uint64
	eligible       bool
	replacementDCS *EtcdVacancyObserver
	following      *targetTransition
}

// PinReplica verifies a streaming source bracketed by linearizable leader
// reads. The caller holds the workspace lock and excludes maintenance.
func (r Runner) PinReplica(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm) (ReplicaPin, error) {
	return r.probeReplica(ctx, q, previous, nil, docker)
}

// Sample fits EtcdVacancyObserver.Sample when composed with a second local
// sampler. No synchronous status is inferred from SQL replay progress.
func (p ReplicaPin) Sample(ctx context.Context) (ReplicaProgress, error) {
	if p.runner.Replacement != nil {
		next, e := p.sampleTarget(ctx, false)
		if e != nil {
			return ReplicaProgress{}, e
		}
		return next.progress(), nil
	}
	next, err := p.runner.probeReplica(ctx, p.request, p.previous, &p, docker)
	if err != nil {
		return ReplicaProgress{}, err
	}
	return next.progress(), nil
}
func (p ReplicaPin) progress() ReplicaProgress {
	return ReplicaProgress{Seat: p.request.DCS.Workspace.Seat, Source: p.previous, ReplayTimeline: p.previous.Timeline, ReplayLSN: p.replay, ReadOnlyRecovery: true, Eligible: p.eligible}
}
func (r Runner) probeReplica(ctx context.Context, q contracts.HASwitchRequest, prev LeaderTerm, pin *ReplicaPin, run command) (ReplicaPin, error) {
	var zero ReplicaPin
	w := q.DCS.Workspace
	if r.Replacement != nil || ctx.Err() != nil || !prev.valid() || prev.Scope != w.Scope || prev.SystemID != q.SystemID || prev.Seat != q.Leader || prev.Seat == w.Seat || q.Action != "inspect" || !q.ValidAt(time.Now()) || !digest.MatchString(r.Image) || !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") {
		return zero, ErrCandidate
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	if w.Seat != "A" {
		m.asStandby(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	}
	id, err := m.runningID(ctx, run)
	if err != nil {
		return zero, ErrCandidate
	}
	mode := "pin"
	if pin != nil {
		if pin.container != id || pin.previous != prev {
			return zero, ErrCandidate
		}
		mode = "sample"
	}
	raw, err := run(ctx, nil, "container", "exec", id, "python3", "-c", replicaScript, q.SystemID, m.alias, w.Scope, "pg-"+strings.ToLower(prev.Seat), strconv.FormatUint(uint64(prev.Timeline), 10), strconv.FormatUint(prev.Cluster, 10), strconv.FormatInt(prev.Revision, 10), strconv.FormatInt(prev.Lease, 10), mode)
	var row struct {
		Eligible    bool
		Started     int64
		Replay      uint64
		SyncAllowed bool `json:"sync_allowed"`
	}
	if err != nil || ctx.Err() != nil || len(raw) > 256 || json.Unmarshal(raw, &row) != nil || row.Started <= 0 || row.Replay == 0 || pin != nil && (pin.boot != row.Started || row.Replay < pin.replay) {
		return zero, ErrCandidate
	}
	return ReplicaPin{runner: r, request: q, previous: prev, container: id, boot: row.Started, replay: row.Replay, eligible: row.Eligible && (w.Replication != "strict_sync" || row.SyncAllowed)}, nil
}

// WithReplicas binds two trusted local probes to the same election. It is
// usable for co-located experimental seats. Remote sampling must authenticate
// each node separately rather than deserializing pins.
func (o EtcdVacancyObserver) WithReplicas(a, b ReplicaPin) (EtcdVacancyObserver, error) {
	wa, wb := a.request.DCS.Workspace, b.request.DCS.Workspace
	if !o.Previous.valid() || a.previous != o.Previous || b.previous != o.Previous || wa.Seat == wb.Seat || wa.Replication != wb.Replication || wa.ManifestSHA256 != wb.ManifestSHA256 || a.request.PrimaryID != b.request.PrimaryID || a.request.DCS.ID != b.request.DCS.ID || a.request.SeedID != b.request.SeedID || a.container == b.container {
		return EtcdVacancyObserver{}, ErrCandidate
	}
	o.StrictSync = wa.Replication == "strict_sync"
	o.Sample = func(ctx context.Context) ([2]ReplicaProgress, error) {
		var out [2]ReplicaProgress
		for i, p := range []ReplicaPin{a, b} {
			r, err := p.Sample(ctx)
			if err != nil {
				return [2]ReplicaProgress{}, err
			}
			out[i] = r
		}
		return out, nil
	}
	return o, nil
}
