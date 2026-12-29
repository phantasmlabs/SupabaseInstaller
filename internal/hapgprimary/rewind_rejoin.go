package hapgprimary

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

var ErrRewindRejoin = errors.New("isolated PostgreSQL rejoin unconfirmed")

// RejoinTrial identifies an isolated handoff and restart, never an admission
// token. Its WAL positions belong to disposable copies only.
type RejoinTrial struct {
	Follower                    RewindFollower
	BeforeRestart, AfterRestart string
}

// VerifyRewindRejoin requires exclusive ownership of all detached inputs
// under the workspace lock. It never attaches an original to a live service.
// Re-sample the real leader and fencing before any subsequent operation.
func (r Runner) VerifyRewindRejoin(ctx context.Context, q contracts.HASwitchRequest, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, f RewindFollower) (RejoinTrial, error) {
	return r.verifyRewindRejoin(ctx, q, leader, proof, snapshot, f, docker)
}

func (r Runner) verifyRewindRejoin(ctx context.Context, q contracts.HASwitchRequest, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, f RewindFollower, run command) (RejoinTrial, error) {
	return r.runRejoin(ctx, q, leader, proof, snapshot, f, run, nil)
}

func (r Runner) runRejoin(ctx context.Context, q contracts.HASwitchRequest, leader LeaderObservation, proof *HandoffEvidence, snapshot RewindSnapshot, f RewindFollower, run command, swap *RewindSwap) (RejoinTrial, error) {
	var empty RejoinTrial
	previous := f.Repair.Preview.Previous
	src, pin := snapshot.Volume()
	old := previous.Scope + "-data-" + strings.ToLower(previous.Seat)
	repairID, ok := strings.CutPrefix(f.Repair.Volume, previous.Scope+"-rewind-repair-")
	followerID, found := strings.CutPrefix(f.Volume, previous.Scope+"-rewind-follow-")
	if !ok || !found || !snapshotID.MatchString(repairID) || !snapshotID.MatchString(followerID) || pin == "" || !f.Repair.Preview.RewindNeeded || f.Repair.Binding != r.repairBinding(q, f.Repair.Volume, old, pin) || f.Binding != fmt.Sprintf("%x", sha256.Sum256([]byte(f.Volume+"\x00"+f.Repair.Binding))) {
		return empty, ErrRewindRejoin
	}
	preview, err := r.dryRunRewind(ctx, q, previous, leader, proof, snapshot, run)
	if err != nil || preview != f.Repair.Preview {
		return empty, ErrRewindRejoin
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	detached := func() bool {
		raw, err := run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+old)
		return err == nil && len(raw) == 0 && detachedRewindVolume(ctx, run, src, RewindSnapshotLabel, pin) && detachedRewindVolume(ctx, run, f.Repair.Volume, RewindRepairLabel, f.Repair.Binding) && detachedRewindVolume(ctx, run, f.Volume, RewindFollowerLabel, f.Binding)
	}
	if !detached() || leader.Ready(previous, proof) != nil || !q.ValidAt(time.Now()) {
		return empty, ErrRewindRejoin
	}
	if swap != nil {
		return r.stageRewindSwap(ctx, q, leader, proof, snapshot, f, run, swap, detached)
	}
	raw, err := run(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--no-healthcheck", "--log-driver=none", "--user", "postgres", "--tmpfs", "/tmp:rw,mode=1777", "--entrypoint", "/bin/bash",
		"--mount", "type=volume,src="+src+",dst=/snapshot,volume-nocopy,readonly",
		"--mount", "type=volume,src="+f.Repair.Volume+",dst=/repair,volume-nocopy,readonly",
		"--mount", "type=volume,src="+f.Volume+",dst=/candidate,volume-nocopy,readonly",
		r.Image, "-euc", rejoinTrialScript, "rejoin", "/snapshot", "/repair", "/candidate", previous.SystemID, fmt.Sprint(leader.term.Timeline), snapshot.ControlSHA256, stageRewindFollower)
	if err != nil || len(raw) > 64 || !detached() || ctx.Err() != nil || !q.ValidAt(time.Now()) || leader.term.ValidateHandoff(previous, proof, leader.strict) != nil {
		return empty, ErrRewindRejoin
	}
	return parseRejoinTrial(raw, f)
}

var trialLSN = regexp.MustCompile(`^[A-F0-9]{1,8}/[A-F0-9]{1,8}$`)

func parseLSN(s string) (uint64, error) {
	if !trialLSN.MatchString(s) {
		return 0, ErrRewindRejoin
	}
	h, l, _ := strings.Cut(s, "/")
	hi, _ := strconv.ParseUint(h, 16, 32)
	lo, _ := strconv.ParseUint(l, 16, 32)
	return hi<<32 | lo, nil
}
func parseRejoinTrial(raw []byte, f RewindFollower) (RejoinTrial, error) {
	x, y, ok := strings.Cut(string(raw), " ")
	y, nl := strings.CutSuffix(y, "\n")
	a, e1 := parseLSN(x)
	b, e2 := parseLSN(y)
	if !ok || !nl || e1 != nil || e2 != nil || a == 0 || b <= a {
		return RejoinTrial{}, ErrRewindRejoin
	}
	return RejoinTrial{f, x, y}, nil
}

// Reconstruct the trusted follower configuration and compare it byte for byte
// with the handed-off candidate. Only ephemeral copies run. Neither copied
// primary settings nor external hooks should run in this networkless trial.
const rejoinTrialScript = rejoinCheckInputs + `
mkdir -m 700 /tmp/rejoin
/bin/bash -euc "$7" stage "$2" "$4" "$5" /tmp/rejoin >/dev/null
diff -qr "$3" /tmp/rejoin >/dev/null
rejoin=/tmp/rejoin
` + rejoinRun + `
printf '%s %s\n' "${positions[1]}" "${positions[2]}"`

const rejoinCheckInputs = `set -o pipefail
export LC_ALL=C
umask 077
for source in "$1" "$3"; do
 test "$(find "$source" ! -type d ! \( -type f -links 1 \) -print | wc -c)" -eq 0
done
test "$(sha256sum "$1/global/pg_control" | cut -d ' ' -f1)" = "$6"
test "$(cat "$1/PG_VERSION")" = 17
for f in standby.signal recovery.signal postmaster.pid backup_label; do test ! -e "$1/$f"; done
test -d "$1/pg_tblspc"
test -z "$(ls -A "$1/pg_tblspc")"
mkdir -m 700 /tmp/rewind-upstream /tmp/rewind-follower
`

const rejoinRun = `cp -a "$1" /tmp/leader
: >/tmp/leader/postgresql.auto.conf
: >/tmp/leader/pg_ident.conf
printf '%s\n' 'local all postgres peer' 'local replication postgres peer' >/tmp/leader/pg_hba.conf
cat >/tmp/leader/postgresql.conf <<CONF
listen_addresses = ''
unix_socket_directories = '/tmp/rewind-upstream'
unix_socket_permissions = 0700
port = 15432
CONF
start(){ pg_ctl -D "$1" -l /tmp/trial.log -w -t 20 start >/dev/null; }
stop(){ pg_ctl -D "$1" -m fast -w -t 15 stop >/dev/null; }
up(){ psql -XAt -v ON_ERROR_STOP=1 -h /tmp/rewind-upstream -p 15432 -d postgres -c "$1"; }
down(){ psql -XAt -v ON_ERROR_STOP=1 -h /tmp/rewind-follower -p 15433 -d postgres -c "$1"; }
start /tmp/leader
test "$(up "select not pg_is_in_recovery() and (pg_control_system()).system_identifier::text='$4' and (pg_control_checkpoint()).timeline_id=$5")" = t
for round in 1 2; do
 start "$rejoin"
 lsn=$(up "select pg_create_restore_point('isolated_rejoin_$round')")
 up 'checkpoint' >/dev/null
 ready=false
 for i in {1..100}; do
  if test "$(down "select pg_is_in_recovery() and current_setting('transaction_read_only')='on' and (pg_control_system()).system_identifier::text='$4' and pg_last_wal_replay_lsn()>='$lsn'::pg_lsn and exists(select from pg_stat_wal_receiver where status='streaming' and received_tli=$5)")" = t &&
    test "$(up "select count(*) from pg_stat_replication where application_name='rewind_follower' and state='streaming' and replay_lsn>='$lsn'::pg_lsn")" = 1; then ready=true; break; fi
  sleep 0.1
 done
 "$ready"
 stop "$rejoin"
 positions[$round]=$lsn
done
stop /tmp/leader`
