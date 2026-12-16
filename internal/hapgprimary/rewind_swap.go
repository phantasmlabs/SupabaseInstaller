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

const RewindSwapLabel = "io.supabase-manager.ha.rewind-swap"

var (
	ErrRewindSwap       = errors.New("isolated PostgreSQL volume switch unconfirmed")
	ErrRewindRolledBack = errors.New("isolated PostgreSQL switch failed and restored the offline copy")
)

// RewindSwap is an isolated rehearsal volume, never a live data mount.
// A nonempty Volume with no Selection is quarantined, including cancellation,
// failed rollback, and a lost Docker reply. Do not attach or reuse it.
type RewindSwap struct {
	Volume, Binding, Selection string
	Trial                      RejoinTrial
}

// SwapRewindCopies requires the workspace lock and exclusive detached inputs.
// It creates a private volume with two copies, atomically replaces its PGDATA
// link, then verifies replication across a restart. On an ordinary failure it
// restores the link without starting the former writer. No production mount,
// leader, or service identity changes. The selected copy has replayed local
// test WAL and must never be used to rejoin the real cluster.
func (r Runner) SwapRewindCopies(ctx context.Context, q contracts.HASwitchRequest, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, f RewindFollower) (RewindSwap, error) {
	var result RewindSwap
	_, err := r.runRejoin(ctx, q, leader, proof, snapshot, f, docker, &result)
	return result, err
}

func (r Runner) stageRewindSwap(ctx context.Context, q contracts.HASwitchRequest, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, f RewindFollower, run command, result *RewindSwap, detached func() bool) (RejoinTrial, error) {
	var empty RejoinTrial
	previous := f.Repair.Preview.Previous
	old := previous.Scope + "-data-" + strings.ToLower(previous.Seat)
	src, _ := snapshot.Volume()
	var nonce [16]byte
	rand.Read(nonce[:])
	dst := fmt.Sprintf("%s-rewind-swap-%x", previous.Scope, nonce)
	binding := fmt.Sprintf("%x", sha256.Sum256([]byte(dst+"\x00"+f.Binding)))
	result.Volume, result.Binding = dst, binding
	raw, err := run(ctx, nil, "volume", "create", "--driver", "local", "--label", RewindSwapLabel+"="+binding, dst)
	ready := func() bool {
		return detached() && detachedRewindVolume(ctx, run, dst, RewindSwapLabel, binding) && ctx.Err() == nil && q.ValidAt(time.Now())
	}
	if err != nil || string(raw) != dst+"\n" || !ready() || leader.Ready(previous, proof) != nil {
		return empty, ErrRewindSwap
	}
	raw, err = run(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--cap-add=SETUID", "--cap-add=SETGID", "--security-opt=no-new-privileges", "--no-healthcheck", "--log-driver=none", "--user", "0", "--tmpfs", "/tmp:rw,mode=1777", "--entrypoint", "/bin/bash",
		"--mount", "type=volume,src="+src+",dst=/snapshot,volume-nocopy,readonly",
		"--mount", "type=volume,src="+f.Repair.Volume+",dst=/repair,volume-nocopy,readonly",
		"--mount", "type=volume,src="+f.Volume+",dst=/candidate,volume-nocopy,readonly",
		"--mount", "type=volume,src="+old+",dst=/former,volume-nocopy,readonly",
		"--mount", "type=volume,src="+dst+",dst=/swap,volume-nocopy",
		r.Image, "-euc", prepareRewindCopy, "prepare", "/swap", rewindSwapScript, "/snapshot", "/repair", "/candidate", previous.SystemID, fmt.Sprint(leader.term.Timeline), snapshot.ControlSHA256, stageRewindFollower, "/former", fmt.Sprint(previous.Timeline))
	if err != nil || len(raw) > 64 || !ready() || leader.term.ValidateHandoff(previous, proof, leader.strict) != nil {
		return empty, ErrRewindSwap
	}
	if string(raw) == "rolled-back\n" {
		result.Selection = "former"
		return empty, ErrRewindRolledBack
	}
	trial, err := parseRejoinTrial(raw, f)
	if err != nil {
		return empty, ErrRewindSwap
	}
	result.Selection, result.Trial = "follower", trial
	return trial, nil
}

const rewindSwapScript = rejoinCheckInputs + `
former=$8
work=${10}
test "$(find "$former" ! -type d ! \( -type f -links 1 \) -print | wc -c)" -eq 0
(
 set -- "$former" "$1" "$4" "$9" "$5" "$6"
` + rewindInputs + `
)
cp -a "$former" "$work/former"
diff -qr "$former" "$work/former" >/dev/null
mkdir -m 700 "$work/follower"
/bin/bash -euc "$7" stage "$2" "$4" "$5" "$work/follower" >/dev/null
diff -qr "$3" "$work/follower" >/dev/null
rejoin=$work/pgdata
ln -s former "$rejoin"
ln -s follower "$work/next"
ln -s former "$work/rollback"
sync -f "$work"
restore() {
 trap - EXIT
 set -e
 # Never retarget a path still in use. If a started instance cannot be
 # stopped, leave the entire volume unconfirmed for inspection.
 for dir in "$work/follower" /tmp/leader; do
  if test -e "$dir/postmaster.pid"; then
   pg_ctl -D "$dir" -m fast -w -t 15 stop >/dev/null
   test ! -e "$dir/postmaster.pid"
  fi
 done
 mv -Tf "$work/rollback" "$rejoin"
 sync -f "$work"
 test "$(readlink "$rejoin")" = former
 diff -qr "$former" "$rejoin" >/dev/null
 echo rolled-back
 exit 0
}
trap restore EXIT
mv -Tf "$work/next" "$rejoin"
sync -f "$work"
test "$(readlink "$rejoin")" = follower
` + rejoinRun + `
test ! -e "$rejoin/postmaster.pid"
test -f "$rejoin/standby.signal"
test "$(readlink "$rejoin")" = follower
diff -qr "$former" "$work/former" >/dev/null
sync -f "$work"
trap - EXIT
printf '%s %s\n' "${positions[1]}" "${positions[2]}"`
