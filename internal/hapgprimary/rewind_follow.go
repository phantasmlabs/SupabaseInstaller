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

const RewindFollowerLabel = "io.supabase-manager.ha.rewind-follower"

var ErrRewindFollower = errors.New("isolated rewind follower not confirmed")

// RewindFollower is only a staging receipt. A trusted isolated harness must
// provide the pinned leader's private Unix socket. Never mount it on a live
// service or promote it on the strength of this receipt.
type RewindFollower struct {
	Repair          RewindRepair
	Volume, Binding string
}

// PrepareRewindFollower requires the workspace lock and exclusive ownership
// of the detached volumes. Re-observe leadership after preparation. The second
// result identifies a possible partial staging volume even on failure.
func (r Runner) PrepareRewindFollower(ctx context.Context, q contracts.HASwitchRequest, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, repair RewindRepair) (RewindFollower, string, error) {
	return r.prepareRewindFollower(ctx, q, leader, proof, snapshot, repair, docker)
}

func (r Runner) prepareRewindFollower(ctx context.Context, q contracts.HASwitchRequest, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, repair RewindRepair, run command) (RewindFollower, string, error) {
	var empty RewindFollower
	previous := repair.Preview.Previous
	_, pin := snapshot.Volume()
	old := previous.Scope + "-data-" + strings.ToLower(previous.Seat)
	id, ok := strings.CutPrefix(repair.Volume, previous.Scope+"-rewind-repair-")
	if !ok || !snapshotID.MatchString(id) || pin == "" || !repair.Preview.RewindNeeded || repair.Binding != r.repairBinding(q, repair.Volume, old, pin) {
		return empty, "", ErrRewindFollower
	}
	preview, err := r.dryRunRewind(ctx, q, previous, leader, proof, snapshot, run)
	if err != nil || preview != repair.Preview || !detachedRewindVolume(ctx, run, repair.Volume, RewindRepairLabel, repair.Binding) {
		return empty, "", ErrRewindFollower
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	dst := fmt.Sprintf("%s-rewind-follow-%x", previous.Scope, nonce)
	binding := fmt.Sprintf("%x", sha256.Sum256([]byte(dst+"\x00"+repair.Binding)))
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	raw, err := run(ctx, nil, "volume", "create", "--driver", "local", "--label", RewindFollowerLabel+"="+binding, dst)
	detached := func() bool {
		return detachedRewindVolume(ctx, run, repair.Volume, RewindRepairLabel, repair.Binding) && detachedRewindVolume(ctx, run, dst, RewindFollowerLabel, binding)
	}
	if err != nil || string(raw) != dst+"\n" || !detached() || leader.Ready(previous, proof) != nil || !q.ValidAt(time.Now()) {
		return empty, dst, ErrRewindFollower
	}
	raw, err = run(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--cap-add=SETUID", "--cap-add=SETGID", "--security-opt=no-new-privileges", "--no-healthcheck", "--log-driver=none", "--user", "0", "--entrypoint", "/bin/bash",
		"--mount", "type=volume,src="+repair.Volume+",dst=/repair,volume-nocopy,readonly",
		"--mount", "type=volume,src="+dst+",dst=/follower,volume-nocopy", r.Image, "-euc", prepareRewindCopy, "prepare", "/follower", stageRewindFollower, "/repair", previous.SystemID, fmt.Sprint(leader.term.Timeline))
	if err != nil || string(raw) != "prepared\n" || !detached() {
		return empty, dst, ErrRewindFollower
	}
	return RewindFollower{repair, dst, binding}, dst, nil
}

// Replace copied server settings only on the new volume. Neither inherited
// recovery hooks nor TCP endpoints belong in the isolated replay harness.
const stageRewindFollower = `set -o pipefail
export LC_ALL=C
umask 077
src=$1
dst=$4
test "$(find "$src" ! -type d ! \( -type f -links 1 \) -print | wc -c)" -eq 0
test "$(cat "$src/PG_VERSION")" = 17
test -s "$src/backup_label"
test -d "$src/pg_tblspc"
test -z "$(ls -A "$src/pg_tblspc")"
for f in standby.signal recovery.signal postmaster.pid; do test ! -e "$src/$f"; done
control=$(pg_controldata "$src" 2>&1)
case "$control" in *WARNING*|*warning*|*ERROR*|*error*) exit 1;; esac
printf "%s\n" "$control" | grep -E "^Database system identifier: +$2$" >/dev/null
printf "%s\n" "$control" | grep -E "^Database cluster state: +in archive recovery$" >/dev/null
printf "%s\n" "$control" | grep -E "^Latest checkpoint.s TimeLineID: +$3$" >/dev/null
cp -a "$src/." "$dst/"
diff -qr "$src" "$dst" >/dev/null
: >"$dst/postgresql.auto.conf"
: >"$dst/pg_ident.conf"
echo 'local all postgres peer' >"$dst/pg_hba.conf"
cat >"$dst/postgresql.conf" <<CONF
listen_addresses = ''
unix_socket_directories = '/tmp/rewind-follower'
unix_socket_permissions = 0700
port = 15433
hot_standby = on
primary_conninfo = 'host=/tmp/rewind-upstream port=15432 user=postgres application_name=rewind_follower'
recovery_target_timeline = '$3'
CONF
touch "$dst/standby.signal"
sync -f "$dst"
echo prepared`
