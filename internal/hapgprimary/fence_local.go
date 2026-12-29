package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"supabase-manager/internal/contracts"
)

// LocalFence is for a co-located Docker lab with exclusive lifecycle ownership.
// It is not host fencing. The caller must exclude out-of-band Docker commands,
// keep the signing key outside of the workload, and keep the original stopped
// container reserved until the handoff has been reconciled.
type LocalFence struct {
	mu                 sync.Mutex
	dcs                EtcdVacancyObserver
	signer             ed25519.PrivateKey
	member             member
	id, boot, finished string
	expires            time.Time
	flush              uint64
	successor          LeaderTerm
	deleted            int64
}

func (f *LocalFence) Previous() LeaderTerm { return f.dcs.Previous }
func (f *LocalFence) Witness() ed25519.PublicKey {
	if len(f.signer) != ed25519.PrivateKeySize {
		return nil
	}
	return append(ed25519.PublicKey(nil), f.signer[ed25519.SeedSize:]...)
}

// PinLocalFence must run while the previous leader still owns its lease.
func (r Runner) PinLocalFence(ctx context.Context, q contracts.HASwitchRequest, dcs EtcdVacancyObserver, signer ed25519.PrivateKey) (*LocalFence, error) {
	if !dcs.valid() || len(signer) != ed25519.PrivateKeySize || !ed25519.NewKeyFromSeed(signer.Seed()).Equal(signer) || !dockerLocal(ctx, docker) {
		return nil, ErrOldWriter
	}
	p := dcs.Previous
	if p.Scope != q.DCS.Workspace.Scope || p.SystemID != q.SystemID || p.Seat != q.Leader {
		return nil, ErrOldWriter
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	if p.Seat != "A" {
		m.asStandby(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	}
	id, err := m.runningID(ctx, docker)
	if err != nil {
		return nil, ErrOldWriter
	}
	f := &LocalFence{dcs: dcs, signer: append(ed25519.PrivateKey(nil), signer...), member: m, id: id, expires: q.DCS.Trust.ExpiresAt}
	state, err := f.state(ctx, docker)
	if err != nil || !state.Running {
		return nil, ErrOldWriter
	}
	f.boot = state.StartedAt
	observation, err := r.observeLeader(ctx, q, docker)
	if err != nil || observation.Term() != p {
		return nil, ErrOldWriter
	}
	state, err = f.state(ctx, docker)
	if err != nil || !state.Running || ctx.Err() != nil {
		return nil, ErrOldWriter
	}
	return f, nil
}

func dockerLocal(ctx context.Context, run command) bool {
	out, err := run(ctx, nil, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "unix:///")
}

type fenceState struct {
	Status, StartedAt, FinishedAt                string
	Running, Paused, Restarting, Dead, OOMKilled bool
}

func (f *LocalFence) state(ctx context.Context, run command) (fenceState, error) {
	var s fenceState
	m := f.member
	c, ok := m.inspect(ctx, run, f.id)
	if !ok || c.Image != m.image || c.HostConfig.RestartPolicy.Name != "no" || len(m.mounts) < 1 || c.State.Running && !m.matches(c) {
		return s, ErrOldWriter
	}
	raw, err := run(ctx, nil, "container", "inspect", "--format", "{{json .State}}", f.id)
	if err != nil || json.Unmarshal(raw, &s) != nil || s.Paused || s.Restarting || s.Dead || s.OOMKilled || s.Running != c.State.Running || s.StartedAt == "" || f.boot != "" && s.StartedAt != f.boot {
		return s, ErrOldWriter
	}
	if s.Running {
		if s.Status != "running" || f.finished != "" {
			return s, ErrOldWriter
		}
	} else {
		start, e := time.Parse(time.RFC3339Nano, s.StartedAt)
		end, e2 := time.Parse(time.RFC3339Nano, s.FinishedAt)
		if s.Status != "exited" || e != nil || e2 != nil || !end.After(start) || f.finished != "" && f.finished != s.FinishedAt {
			return s, ErrOldWriter
		}
	}
	raw, err = run(ctx, nil, "container", "ls", "--all", "--no-trunc", "--filter", "volume="+m.mounts[0].Source, "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(string(raw)) != f.id {
		return s, ErrOldWriter
	}
	return s, nil
}

// Stop never force-kills a process, removes a container or mutates a volume.
// A lost stop response can be reconciled by calling Stop again.
func (f *LocalFence) Stop(ctx context.Context) error {
	return f.stop(ctx, docker, f.dcs.vacant)
}
func (f *LocalFence) stop(ctx context.Context, run command, vacant func(context.Context) (bool, error)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !dockerID.MatchString(f.id) || f.boot == "" || !f.dcs.valid() || !dockerLocal(ctx, run) || !time.Now().Before(f.expires) {
		return ErrOldWriter
	}
	s, err := f.state(ctx, run)
	if err != nil {
		return ErrOldWriter
	}
	if s.Running {
		// Never stop a running member if a lease has appeared since election.
		if ok, e := vacant(ctx); e != nil || !ok || ctx.Err() != nil || !time.Now().Before(f.expires) {
			return ErrOldWriter
		}
		if _, err = run(ctx, nil, "container", "stop", "--time", "-1", f.id); err != nil {
			return ErrOldWriter
		}
		s, err = f.state(ctx, run)
		if err != nil || s.Running {
			return ErrOldWriter
		}
	}
	f.finished = s.FinishedAt
	flush, err := f.offline(ctx, run)
	if err != nil || f.flush != 0 && f.flush != flush {
		return ErrOldWriter
	}
	f.flush = flush
	return nil
}

// Checkpoint location alone is the start of a record. Use pg_waldump's
// validated shutdown record and the following zero-length tail to obtain
// the actual replay endpoint. Refuse corrupt, incomplete or extra records.
const fenceWAL = `set -o pipefail
export LC_ALL=C
d=/var/lib/postgresql/data
test "$(cat "$d/PG_VERSION")" = 17
for p in postmaster.pid standby.signal recovery.signal backup_label; do
 test ! -e "$d/$p" && test ! -L "$d/$p" || exit 1
done
for p in global global/pg_control pg_wal; do test ! -L "$d/$p"; done
control=$(pg_controldata "$d" 2>&1)
case "$control" in *WARNING*|*warning*|*ERROR*|*error*) exit 1;; esac
field(){ printf '%s\n' "$control" | awk -F ': *' -v k="$1" '$1==k{print $2}'; }
test "$(field 'Database cluster state')" = 'shut down'
test "$(field 'Database system identifier')" = "$1"
test "$(field "Latest checkpoint's TimeLineID")" = "$2"
start=$(field 'Latest checkpoint location')
test "$start" = "$(field "Latest checkpoint's REDO location")"
printf '%s\n' "$start"
pg_waldump -p "$d/pg_wal" --timeline="$2" --start="$start" -n 2 2>&1 && exit 1
exit 0`

var shutdownRecord = regexp.MustCompile(`^rmgr: XLOG +len \(rec/tot\): +([0-9]+)/ +([0-9]+), tx: +0, lsn: ([0-9A-F]+/[0-9A-F]+), prev [0-9A-F]+/[0-9A-F]+, desc: CHECKPOINT_SHUTDOWN redo ([0-9A-F]+/[0-9A-F]+); tli ([0-9]+); .*; shutdown$`)
var shutdownTail = regexp.MustCompile(`^pg_waldump: error: error in WAL record at ([0-9A-F]+/[0-9A-F]+): invalid record length at ([0-9A-F]+/[0-9A-F]+): expected at least 24, got 0$`)

func shutdownLSN(raw []byte, timeline uint32) (uint64, error) {
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		return 0, ErrOldWriter
	}
	if strings.HasPrefix(lines[1], "pg_waldump:") {
		lines[1], lines[2] = lines[2], lines[1]
	}
	record, tail := shutdownRecord.FindStringSubmatch(lines[1]), shutdownTail.FindStringSubmatch(lines[2])
	if record == nil || tail == nil || record[1] != record[2] || record[5] != strconv.FormatUint(uint64(timeline), 10) {
		return 0, ErrOldWriter
	}
	start, err := parseLSN(lines[0])
	if err != nil || start == 0 || start%8 != 0 {
		return 0, ErrOldWriter
	}
	for _, s := range []string{record[3], record[4], tail[1]} {
		if n, e := parseLSN(s); e != nil || n != start {
			return 0, ErrOldWriter
		}
	}
	length, err := strconv.ParseUint(record[1], 10, 16)
	end, e := parseLSN(tail[2])
	if err != nil || e != nil || length < 24 || length > 8192 || end <= start || end-start != (length+7)&^7 {
		return 0, ErrOldWriter
	}
	return end, nil
}

func (f *LocalFence) offline(ctx context.Context, run command) (uint64, error) {
	p := f.Previous()
	raw, err := run(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--log-driver=none", "--no-healthcheck", "--security-opt=no-new-privileges", "--user", "postgres", "--mount", "type=volume,src="+f.member.mounts[0].Source+",dst=/var/lib/postgresql/data,volume-nocopy,readonly", "--entrypoint", "/bin/bash", f.member.image, "-euc", fenceWAL, "inspect", p.SystemID, strconv.FormatUint(uint64(p.Timeline), 10))
	if err != nil || len(raw) > 2048 {
		return 0, ErrOldWriter
	}
	state, err := f.state(ctx, run)
	if err != nil || state.Running || ctx.Err() != nil {
		return 0, ErrOldWriter
	}
	return shutdownLSN(raw, p.Timeline)
}

// Probe is the signed, nonce-bound IsolationProbe. Recheck the exact boot,
// durable WAL endpoint, exclusive volume and uninterrupted DCS history on
// every challenge, including the acquisition of the successor lease.
func (f *LocalFence) Probe(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.flush == 0 || f.finished == "" || len(f.signer) != ed25519.PrivateKeySize || q.Previous != f.Previous() || q.Nonce == [32]byte{} || !time.Now().Before(f.expires) {
		return 0, nil, ErrOldWriter
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	if !dockerLocal(ctx, docker) {
		return 0, nil, ErrOldWriter
	}
	state, err := f.state(ctx, docker)
	if err != nil || state.Running {
		return 0, nil, ErrOldWriter
	}
	flush, err := f.offline(ctx, docker)
	if err != nil || flush != f.flush {
		return 0, nil, ErrOldWriter
	}
	tr := f.dcs.transport()
	defer tr.CloseIdleConnections()
	if !f.fenceHistory(q, func(ops []dcsOp) (int64, []dcsRead, error) { return f.dcs.read(ctx, tr, ops) }) || ctx.Err() != nil || !time.Now().Before(f.expires) {
		return 0, nil, ErrOldWriter
	}
	return flush, ed25519.Sign(f.signer, q.SigningBytes(flush)), nil
}

// Called with f.mu held. Cache only a proven succession, never a vacancy.
func (f *LocalFence) fenceHistory(q IsolationChallenge, read func([]dcsOp) (int64, []dcsRead, error)) bool {
	p, c := q.Previous, q.Current
	if p != f.Previous() || !p.valid() || q.DeletedAt <= p.Revision || q.Candidate == p.Seat || (q.Candidate != "A" && q.Candidate != "B" && q.Candidate != "C") {
		return false
	}
	if c != (LeaderTerm{}) && (!c.valid() || c.Seat != q.Candidate || c.Scope != p.Scope || c.Cluster != p.Cluster || c.SystemID != p.SystemID || c.Lease == p.Lease || c.Timeline <= p.Timeline || c.Revision <= q.DeletedAt) {
		return false
	}
	prefix := "/service/" + p.Scope + "/"
	key := []byte(prefix + "leader")
	matches := func(row dcsRead, term LeaderTerm) bool {
		if term == (LeaderTerm{}) {
			return row.Count == 0 && len(row.KVs) == 0
		}
		return row.Count == 1 && len(row.KVs) == 1 && row.KVs[0].Created == term.Revision && row.KVs[0].Lease == term.Lease && string(row.KVs[0].Value) == "pg-"+strings.ToLower(term.Seat)
	}
	live := func() int64 {
		var ops []dcsOp
		for _, k := range []string{"leader", "initialize", "config", "maintenance", "failover"} {
			ops = append(ops, dcsOp{dcsRange{Key: []byte(prefix + k)}})
		}
		rev, rows, err := read(ops)
		if err != nil || len(rows) != 5 || !matches(rows[0], c) || len(rows[1].KVs) != 1 || string(rows[1].KVs[0].Value) != p.SystemID || len(rows[2].KVs) != 1 || rows[3].Count != 0 || rows[4].Count != 0 {
			return 0
		}
		var cfg map[string]any
		if json.Unmarshal(rows[2].KVs[0].Value, &cfg) != nil || cfg == nil {
			return 0
		}
		if pause, ok := cfg["pause"]; ok && pause != false {
			return 0
		}
		return rev
	}
	if f.successor != (LeaderTerm{}) {
		// A linearizable read still checks lease, create revision, seat,
		// maintenance and cluster identity after etcd compacts history.
		return c == f.successor && q.DeletedAt == f.deleted && live() >= c.Revision
	}
	end := live()
	if end < q.DeletedAt || end < c.Revision || end == math.MaxInt64 {
		return false
	}
	// A live key retaining its create revision proves it has not been
	// deleted and reacquired since then, even on a busy cluster.
	until := end
	if c.Revision > 0 {
		until = c.Revision
	}
	if until-q.DeletedAt > 4096 {
		return false
	}
	for at := q.DeletedAt - 1; at <= until; {
		var ops []dcsOp
		for len(ops) < 96 && at <= until {
			ops = append(ops, dcsOp{dcsRange{Key: key, Revision: at}})
			at++
		}
		rev, rows, err := read(ops)
		if err != nil || rev != end || len(rows) != len(ops) {
			return false
		}
		for i, row := range rows {
			n := ops[i].Range.Revision
			var want LeaderTerm
			if n < q.DeletedAt {
				want = p
			} else if n >= c.Revision {
				want = c
			}
			if !matches(row, want) {
				return false
			}
		}
	}
	if live() != end {
		return false
	}
	if c != (LeaderTerm{}) {
		f.successor, f.deleted = c, q.DeletedAt
	}
	return true
}

// fenceHistory checks a fresh challenge without retaining a renewal cache.
func fenceHistory(q IsolationChallenge, read func([]dcsOp) (int64, []dcsRead, error)) bool {
	f := LocalFence{dcs: EtcdVacancyObserver{Previous: q.Previous}}
	return f.fenceHistory(q, read)
}
