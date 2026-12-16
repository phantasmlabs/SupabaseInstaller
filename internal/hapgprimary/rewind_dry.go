package hapgprimary

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

const RewindSnapshotLabel = "io.supabase-manager.ha.rewind-snapshot"

var ErrRewindDryRun = errors.New("offline rewind rehearsal not confirmed")

// RewindSnapshot is supplied by a trusted snapshot provider, never inferred
// from a volume name or an untrusted HTTP request. Capture a detached, cleanly
// stopped copy of the new leader, including its timeline history. Never give
// the diagnostic a live writer volume or network credentials.
type RewindSnapshot struct {
	Leader            LeaderTerm
	ID, ControlSHA256 string
}

// Volume returns the expected Docker name and ownership label value.
func (s RewindSnapshot) Volume() (name, binding string) {
	t := s.Leader
	if !t.valid() || !strings.HasPrefix(t.Scope, "sbi-ha-") || !snapshotID.MatchString(strings.TrimPrefix(t.Scope, "sbi-ha-")) || !snapshotID.MatchString(s.ID) || !nodeidentity.ValidFingerprint(s.ControlSHA256) {
		return "", ""
	}
	name = t.Scope + "-rewind-" + s.ID
	raw := fmt.Sprintf("rewind-v1:%s:%s:%s:%d:%d:%d:%d:%s", name, t.SystemID, t.Seat, t.Cluster, t.Revision, t.Lease, t.Timeline, s.ControlSHA256)
	return name, fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
}

var snapshotID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// A completed preview is diagnostic only. Do not turn it into an authorization
// to copy files, promote a node or allow it back into service.
type RewindPreview struct {
	Previous, Leader             LeaderTerm
	SnapshotID                   string
	RewindNeeded                 bool
	DivergenceLSN, CheckpointLSN string
}

// DryRunRewind must run under the former writer's workspace lock and with
// exclusive ownership of the detached snapshot. Only pg_rewind --dry-run
// is supported. No write path or automatic crash recovery is exposed.
func (r Runner) DryRunRewind(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot) (RewindPreview, error) {
	return r.dryRunRewind(ctx, q, previous, leader, proof, snapshot, docker)
}

const rewindInputs = `set -o pipefail
export LC_ALL=C
target=$1
source=$2
check_data() {
 d=$1
 for file in "$d/global" "$d/global/pg_control" "$d/PG_VERSION" "$d/pg_wal" "$d/pg_tblspc"; do
  test ! -L "$file"
 done
 for file in "$d/postmaster.pid" "$d/standby.signal" "$d/recovery.signal" "$d/backup_label"; do
  test ! -e "$file"
  test ! -L "$file"
 done
 test "$(cat "$d/PG_VERSION")" = 17
 test -f "$d/global/pg_control"
 test -d "$d/pg_wal"
 test -d "$d/pg_tblspc"
 shopt -s nullglob dotglob
 tablespaces=("$d/pg_tblspc"/*)
 test "${#tablespaces[@]}" -eq 0
 control=$(pg_controldata "$d" 2>&1)
 case "$control" in *WARNING*|*warning*|*ERROR*|*error*) exit 1;; esac
 test "$(printf '%s\n' "$control" | awk -F ': *' '/^Database system identifier:/ {print $2}')" = "$2"
 test "$(printf '%s\n' "$control" | awk -F ': *' '/^Database cluster state:/ {print $2}')" = "shut down"
 test "$(printf '%s\n' "$control" | awk -F ': *' '/^Latest checkpoint.s TimeLineID:/ {print $2}')" = "$3"
}
check_data "$target" "$3" "$4"
check_data "$source" "$3" "$5"
test "$(sha256sum "$source/global/pg_control" | cut -d ' ' -f1)" = "$6"
`

const rewindCheck = rewindInputs + `exec pg_rewind --dry-run --no-ensure-shutdown --target-pgdata="$target" --source-pgdata="$source" 2>&1`

func (r Runner) dryRunRewind(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, run command) (RewindPreview, error) {
	var empty RewindPreview
	name, binding := snapshot.Volume()
	if name == "" || snapshot.Leader != leader.term || q.Leader != leader.term.Seat || q.Leader == previous.Seat || ctx.Err() != nil {
		return empty, ErrRewindTarget
	}
	if err := leader.Ready(previous, proof); err != nil {
		return empty, err
	}
	ctx, cancel := context.WithDeadline(ctx, leader.started.Add(leaderLifetime))
	defer cancel()
	report, err := r.inspectOldPrimary(ctx, q, previous, run)
	if err != nil {
		return empty, err
	}
	if err = report.AllowDryRun(leader, proof); err != nil {
		return empty, err
	}
	raw, err := run(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
	var v struct {
		Name, Driver, Scope string
		Labels, Options     map[string]string
	}
	if err != nil || json.Unmarshal(raw, &v) != nil || v.Name != name || v.Driver != "local" || v.Scope != "local" || len(v.Options) != 0 || v.Labels[RewindSnapshotLabel] != binding {
		return empty, ErrRewindTarget
	}
	target := previous.Scope + "-data-" + strings.ToLower(previous.Seat)
	for _, volume := range []string{name, target} {
		raw, err = run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+volume)
		if err != nil || len(raw) != 0 {
			return empty, ErrRewindTarget
		}
	}
	if err = report.AllowDryRun(leader, proof); err != nil {
		return empty, err
	}
	const oldPath = "/var/lib/postgresql/data"
	const newPath = "/rewind-source"
	raw, err = run(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--log-driver=none", "--security-opt=no-new-privileges", "--no-healthcheck", "--user", "postgres", "--entrypoint", "/bin/bash",
		"--mount", "type=volume,src="+target+",dst="+oldPath+",volume-nocopy,readonly",
		"--mount", "type=volume,src="+name+",dst="+newPath+",volume-nocopy,readonly", r.Image, "-euc", rewindCheck, "preview", oldPath, newPath, previous.SystemID, fmt.Sprint(previous.Timeline), fmt.Sprint(leader.term.Timeline), snapshot.ControlSHA256)
	if err != nil || ctx.Err() != nil || report.AllowDryRun(leader, proof) != nil || !q.ValidAt(time.Now()) || len(raw) > 2048 {
		return empty, ErrRewindDryRun
	}
	return rewindOutput(raw, previous, snapshot)
}

var rewindLog = regexp.MustCompile(`^pg_rewind: servers diverged at WAL location ([0-9A-F]{1,8}/[0-9A-F]{1,8}) on timeline ([0-9]+)\n(?:pg_rewind: rewinding from last common checkpoint at ([0-9A-F]{1,8}/[0-9A-F]{1,8}) on timeline ([0-9]+)\npg_rewind: Done!|pg_rewind: no rewind required)\n$`)

func rewindOutput(raw []byte, previous LeaderTerm, snapshot RewindSnapshot) (RewindPreview, error) {
	match := rewindLog.FindSubmatch(raw)
	if match == nil || string(match[2]) != strconv.FormatUint(uint64(previous.Timeline), 10) {
		return RewindPreview{}, ErrRewindDryRun
	}
	result := RewindPreview{Previous: previous, Leader: snapshot.Leader, SnapshotID: snapshot.ID, DivergenceLSN: string(match[1])}
	if len(match[3]) > 0 {
		if string(match[4]) != string(match[2]) {
			return RewindPreview{}, ErrRewindDryRun
		}
		result.RewindNeeded = true
		result.CheckpointLSN = string(match[3])
	}
	return result, nil
}
