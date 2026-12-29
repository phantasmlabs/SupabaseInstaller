package hapgprimary

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

const RewindRepairLabel = "io.supabase-manager.ha.rewind-repair"

var ErrRewindRepair = errors.New("isolated rewind copy not confirmed")

// RewindRepair describes an offline copy still requiring WAL recovery. This
// receipt must never be treated as authorization to start it or replace data.
type RewindRepair struct {
	Preview         RewindPreview
	Volume, Binding string
}

// RepairRewindCopy requires the workspace lock and exclusive ownership of
// both inputs throughout the operation. As with snapshot capture, the second
// result identifies a possible partial volume on failure. Never reuse it.
func (r Runner) RepairRewindCopy(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot) (RewindRepair, string, error) {
	return r.repairRewindCopy(ctx, q, previous, leader, proof, snapshot, docker)
}

func (r Runner) repairRewindCopy(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, run command) (RewindRepair, string, error) {
	return r.buildRewindCopy(ctx, q, previous, leader, proof, snapshot, run, false)
}

func (r Runner) buildRewindCopy(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, run command, handoff bool) (RewindRepair, string, error) {
	var empty RewindRepair
	preview, err := r.dryRunRewind(ctx, q, previous, leader, proof, snapshot, run)
	if err != nil {
		return empty, "", err
	}
	if !preview.RewindNeeded {
		return empty, "", ErrRewindRepair
	}
	source, pin := snapshot.Volume()
	old := previous.Scope + "-data-" + strings.ToLower(previous.Seat)
	var nonce [16]byte
	rand.Read(nonce[:])
	kind, label, script := "repair", RewindRepairLabel, repairRewind
	if handoff {
		kind, label = "handoff", RewindHandoffLabel
		script += cleanFollowerSettings(leader.term.Seat, previous.Seat, q.DCS.Workspace.MaxConnections)
	}
	dst := fmt.Sprintf("%s-rewind-%s-%x", previous.Scope, kind, nonce)
	binding := r.repairBinding(q, dst, old, pin)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	raw, err := run(ctx, nil, "volume", "create", "--driver", "local", "--label", label+"="+binding, dst)
	detached := func() bool {
		if !detachedRewindVolume(ctx, run, dst, label, binding) || !detachedRewindVolume(ctx, run, source, RewindSnapshotLabel, pin) {
			return false
		}
		raw, err := run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+old)
		return err == nil && len(raw) == 0 && ctx.Err() == nil
	}
	if err != nil || string(raw) != dst+"\n" || !detached() || leader.Ready(previous, proof) != nil || !q.ValidAt(time.Now()) {
		return empty, dst, ErrRewindRepair
	}
	// Only an isolated new copy is mutated. The leadership sample can expire
	// during copying, so any later rejoin must obtain a new observation.
	raw, err = run(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--cap-add=SETUID", "--cap-add=SETGID", "--security-opt=no-new-privileges", "--no-healthcheck", "--log-driver=none", "--user", "0", "--entrypoint", "/bin/bash",
		"--mount", "type=volume,src="+old+",dst=/former,volume-nocopy,readonly",
		"--mount", "type=volume,src="+source+",dst=/source,volume-nocopy,readonly",
		"--mount", "type=volume,src="+dst+",dst=/repair,volume-nocopy", r.Image, "-euc", prepareRewindCopy, "prepare", "/repair", script, "/former", "/source", previous.SystemID, fmt.Sprint(previous.Timeline), fmt.Sprint(snapshot.Leader.Timeline), snapshot.ControlSHA256)
	if err != nil || len(raw) > 2048 || !detached() {
		return empty, dst, ErrRewindRepair
	}
	got, err := rewindOutput(raw, previous, snapshot)
	if err != nil || got != preview {
		return empty, dst, ErrRewindRepair
	}
	return RewindRepair{preview, dst, binding}, dst, nil
}

const prepareRewindCopy = `shopt -s nullglob dotglob
entries=("$1"/*)
test "${#entries[@]}" -eq 0
chmod 0700 "$1"
chown postgres:postgres "$1"
exec su-exec postgres /bin/bash -euc "$2" repair "${@:3}" "$1"`

const repairRewind = `set -o pipefail
umask 077
invalid=$(find "$1" "$2" ! -type d ! \( -type f -links 1 \) -print | wc -c)
test "$invalid" -eq 0
` + rewindInputs + `
dst=$7
cp -a "$target/." "$dst/"
diff -qr "$target" "$dst" >/dev/null
pg_rewind --no-ensure-shutdown --target-pgdata="$dst" --source-pgdata="$source" 2>&1
test -s "$dst/backup_label"
test ! -e "$dst/postmaster.pid"
test ! -e "$dst/standby.signal"
test ! -e "$dst/recovery.signal"
control=$(pg_controldata "$dst" 2>&1)
case "$control" in *WARNING*|*warning*|*ERROR*|*error*) exit 1;; esac
printf "%s\n" "$control" | grep -E "^Database system identifier: +$3$" >/dev/null
printf "%s\n" "$control" | grep -E "^Database cluster state: +in archive recovery$" >/dev/null
printf "%s\n" "$control" | grep -E "^Latest checkpoint.s TimeLineID: +$5$" >/dev/null
sync -f "$dst"`

func (r Runner) repairBinding(q contracts.HASwitchRequest, dst, old, pin string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{dst, old, q.PrimaryID, q.ID, pin, r.Image}, "\x00"))))
}
