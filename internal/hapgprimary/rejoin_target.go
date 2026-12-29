package hapgprimary

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// RejoinTarget runs under the receiving Agent's exclusive workspace and
// trust locks. Credentials are preinstalled locally, never supplied by the
// archive. Guard must confirm fresh independent isolation of the prior writer.
type RejoinTarget struct {
	Runner            Runner
	Request           contracts.HASwitchRequest
	DCS               EtcdVacancyObserver
	Guard             func(context.Context, HandoffEvidence) error
	Password, RootKey []byte
	MinReplay         uint64
}

func (RejoinTarget) Format(w fmt.State, _ rune) { _, _ = w.Write([]byte("[redacted rejoin target]")) }

func (RejoinTarget) LogValue() slog.Value { return slog.StringValue("[redacted rejoin target]") }

type targetAuthority struct {
	term     LeaderTerm
	previous LeaderTerm
}

func (t RejoinTarget) valid(h HandoffEvidence) bool {
	q, r := t.Request, t.Runner
	w := q.DCS.Workspace
	now := time.Now()
	if t.Guard == nil || !t.DCS.valid() || t.DCS.Previous != h.Previous || h.Previous.Seat == h.Current.Seat ||
		h.Previous.Seat != w.Seat || q.Leader != h.Current.Seat || q.Action != "ready" || q.SystemID != h.Current.SystemID ||
		w.Scope != h.Current.Scope || !q.ValidAt(now) ||
		!digest.MatchString(r.Image) || !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") ||
		t.DCS.StrictSync != (w.Replication == "strict_sync") || h.Current.ValidateHandoff(h.Previous, &h, t.DCS.StrictSync) != nil ||
		t.MinReplay < h.ReplayLSN || !contracts.ValidHARootKey(t.RootKey) || len(t.Password) != 43 {
		return false
	}
	if w.Seat == "A" {
		return (contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS, Action: "start", Password: string(t.Password)}).ValidAt(now)
	}
	return (contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS, Action: "start", Password: string(t.Password), RootKey: t.RootKey}).ValidAt(now)
}

func (t RejoinTarget) seat(h HandoffEvidence) *localSeat {
	return &localSeat{request: t.Request, dcs: t.DCS, revision: h.Current.Revision, minReplay: t.MinReplay, target: &targetAuthority{term: h.Current, previous: h.Previous}}
}

func (t RejoinTarget) Check(ctx context.Context, h HandoffEvidence) error {
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	if ctx.Err() != nil || !t.valid(h) || t.Guard(ctx, h) != nil || !t.seat(h).member(ctx, false) || ctx.Err() != nil {
		return ErrRewindHandoff
	}
	return nil
}

// Read both registrations in the same linearizable snapshot. The prior
// member must disappear before importing and acquire a fresh restricted
// lease after startup, while the same promoted writer remains authoritative.
func (a *targetAuthority) member(ctx context.Context, s *localSeat, present bool) bool {
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	tr := s.dcs.transport()
	defer tr.CloseIdleConnections()
	var ops []dcsOp
	for _, key := range []string{"leader", "initialize", "config", "failover", "maintenance", "members/pg-" + strings.ToLower(a.term.Seat), "members/pg-" + strings.ToLower(a.previous.Seat)} {
		ops = append(ops, dcsOp{dcsRange{Key: []byte("/service/" + a.term.Scope + "/" + key)}})
	}
	rev, rows, e := s.dcs.read(ctx, tr, ops)
	return e == nil && rev >= a.term.Revision && a.accept(s, rows, present) && ctx.Err() == nil
}

func (a *targetAuthority) accept(s *localSeat, rows []dcsRead, present bool) bool {
	if len(rows) != 7 {
		return false
	}
	for i, row := range rows {
		if row.More || row.Count != len(row.KVs) || row.Count > 1 {
			return false
		}
		if i < 6 && (row.Count == 1) != (i != 3 && i != 4) {
			return false
		}
	}
	leader, writer := rows[0].KVs[0], rows[5].KVs[0]
	term := a.term
	if string(leader.Value) != "pg-"+strings.ToLower(term.Seat) || leader.Lease != term.Lease || leader.Created != term.Revision || leader.Modified != term.Revision ||
		string(rows[1].KVs[0].Value) != term.SystemID || writer.Lease != term.Lease || writer.Created <= 0 {
		return false
	}
	var role struct {
		Role, State string
		Timeline    uint32
	}
	var policy map[string]any
	if json.Unmarshal(writer.Value, &role) != nil || (role.Role != "primary" && role.Role != "master") || role.State != "running" || role.Timeline != term.Timeline || json.Unmarshal(rows[2].KVs[0].Value, &policy) != nil || policy == nil {
		return false
	}
	if pause, ok := policy["pause"]; ok && pause != false {
		return false
	}
	if s.dcs.StrictSync && (policy["synchronous_mode"] != true || policy["synchronous_mode_strict"] != true || policy["synchronous_node_count"] != float64(1)) {
		return false
	}
	if present && rows[6].Count == 1 {
		lease := rows[6].KVs[0].Lease
		if lease == term.Lease || lease == a.previous.Lease {
			return false
		}
	}
	return s.check(rows[6], present)
}

var importedNonce = regexp.MustCompile("^[0-9a-f]{32}$")

func importedSeat(pin CleanStandby, h HandoffEvidence) bool {
	prefix := h.Current.Scope + "-rejoin-" + strings.ToLower(h.Previous.Seat) + "-"
	nonce := strings.TrimSuffix(strings.TrimPrefix(pin.Volume, prefix), "-data")
	return pin.Leader == h.Current && pin.Seat == h.Previous.Seat && pin.Volume == prefix+nonce+"-data" && importedNonce.MatchString(nonce) && dockerID.MatchString(pin.Binding)
}

func (t RejoinTarget) Join(ctx context.Context, h HandoffEvidence, pin CleanStandby) (LocalRejoin, error) {
	var c LocalRejoin
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if !importedSeat(pin, h) || t.Check(ctx, h) != nil || !dockerLocal(ctx, docker) {
		return c, ErrRewindHandoff
	}
	q := t.Request
	req := contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS, Action: "start", Password: string(t.Password)}
	cfg, e := restrictedConfig(req)
	defer clear(cfg)
	if e != nil {
		return c, ErrRewindHandoff
	}
	m := t.Runner.member(req)
	// One deterministic container name per seat, independent of archive ID.
	// A second delivery cannot launch a competing copy.
	m.name += "-replacement"
	if !m.environment(ctx, docker) {
		return c, ErrRewindHandoff
	}
	c.pin, c.Standby, c.node = pin, pin, m
	seat := t.seat(h)
	valid := func() bool {
		sample, end := context.WithTimeout(ctx, leaderLifetime)
		defer end()
		return sample.Err() == nil && q.ValidAt(time.Now()) && t.Guard(sample, h) == nil && sample.Err() == nil
	}
	e = c.startSeat(ctx, m, seat, t.RootKey, cfg, valid)
	return c, e
}

// This host cannot inspect the source Docker daemon. Verify the TLS WAL
// receiver against the exact leader, including its reported end position,
// and the replay watermark from the authenticated offline handoff.
func (c *LocalRejoin) verifyTarget(ctx context.Context, guard func() bool) error {
	s, term := c.joined, c.pin.Leader
	if !s.request.ValidAt(time.Now()) || !s.member(ctx, true) {
		return ErrRewindHandoff
	}
	script := replicaScript + "\n" + seatCheck + "\n" + targetWatermark
	raw, e := docker(ctx, nil, "container", "exec", c.ContainerID, "python3", "-c", script, term.SystemID, c.node.alias, term.Scope, "pg-"+strings.ToLower(term.Seat), fmt.Sprint(term.Timeline), fmt.Sprint(term.Cluster), fmt.Sprint(term.Revision), fmt.Sprint(term.Lease), "pin")
	row, e2 := s.decodeTarget(raw)
	if e != nil || e2 != nil || !guard() || !s.member(ctx, true) {
		return ErrRewindHandoff
	}
	c.StandbyStatus = StandbyStatus{Standby: c.pin, InRecovery: true, ReadOnly: true, TLS: true, Streaming: true, Flush: row.Flush, Replay: row.Replay}
	s.minReplay, s.boot = row.Replay, row.Started
	return nil
}

type targetProgress struct {
	Started       int64
	Replay, Flush uint64
	Eligible      *bool
}

func (s *localSeat) decodeTarget(raw []byte) (targetProgress, error) {
	var row targetProgress
	sample, mark, ok := bytes.Cut(raw, []byte("\n"))
	if len(raw) > 256 || !ok || json.Unmarshal(sample, &row) != nil || row.Started <= 0 || row.Eligible == nil || *row.Eligible || s.boot != 0 && s.boot != row.Started || row.Replay < s.minReplay || json.Unmarshal(mark, &row.Flush) != nil || row.Flush == 0 || row.Replay < row.Flush {
		return targetProgress{}, ErrRewindHandoff
	}
	return row, nil
}

const targetWatermark = `
with conn.cursor() as cur:
    cur.execute("SELECT (latest_end_lsn - '0/0'::pg_lsn)::bigint FROM pg_stat_wal_receiver WHERE status='streaming'")
    flush, = cur.fetchone()
    require(flush is not None and flush > 0)
print(flush)
`
