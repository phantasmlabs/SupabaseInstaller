package hapgprimary

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

const RewindHandoffLabel = "io.supabase-manager.ha.rewind-handoff"

var ErrRewindHandoff = errors.New("clean standby handoff unconfirmed")
var ErrRewindQuarantine = errors.New("standby shutdown unconfirmed; quarantine volume")

// Rebuild from the two original read-only inputs. The handoff path accepts
// neither a rehearsal volume nor a caller-provided connection string. Disable
// inbound TCP, copied hooks and external clients until independently admitted.
// The trusted runtime mounts the verified CA and a private replication-only
// pgpass under /run/supabase-ha. No password goes into PGDATA.
func cleanFollowerSettings(leader, seat string, connections int) string {
	return strings.NewReplacer("@limit@", strconv.Itoa(connections), "@leader@", strings.ToLower(leader), "@seat@", strings.ToLower(seat)).Replace(`
umask 077
: >"$dst/postgresql.auto.conf"
echo 'rejoin postgres supabase_admin' >"$dst/pg_ident.conf"
printf '%s\n' 'local all postgres peer' 'local all supabase_admin peer map=rejoin' >"$dst/pg_hba.conf"
cat >"$dst/postgresql.conf" <<CONF
listen_addresses = ''
unix_socket_directories = '/var/run/postgresql'
unix_socket_permissions = 0700
port = 5432
hot_standby = on
max_connections = @limit@
wal_log_hints = on
primary_conninfo = 'host=pg-@leader@ port=5432 user=ha_repl application_name=pg-@seat@ sslmode=verify-full sslrootcert=/run/supabase-ha/tls/pg-ca.crt passfile=/run/supabase-ha/pgpass connect_timeout=5'
recovery_target_timeline = '$5'
CONF
touch "$dst/standby.signal"
sync -f "$dst"`)
}

// CleanStandby names only the newly created volume. Start must atomically
// recheck local maintenance authority and ownership, keep the original
// offline, prohibit promotion and exclude all client traffic.
type CleanStandby struct {
	Volume, Binding, Seat string
	Leader                LeaderTerm
}

// StandbyStatus must be independently measured on both ends of the same
// physical stream. Flush is sampled before waiting for follower Replay.
type StandbyStatus struct {
	Standby                              CleanStandby
	InRecovery, ReadOnly, Streaming, TLS bool
	Flush, Replay                        uint64
}

type RejoinRuntime struct {
	Observe func(context.Context) (LeaderObservation, HandoffEvidence, error)
	Start   func(context.Context, CleanStandby) error
	Inspect func(context.Context, CleanStandby) (StandbyStatus, error)
	Stop    func(context.Context, CleanStandby) error
}

// RejoinCleanStandby runs under the trusted workspace lock, with exclusive
// ownership of the old primary and snapshot. On failure retain any returned
// volume for investigation. Never automatically restart the old writer.
func (r Runner) RejoinCleanStandby(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, snapshot RewindSnapshot, x RejoinRuntime) (StandbyStatus, string, error) {
	return r.rejoinCleanStandby(ctx, q, previous, snapshot, x, docker)
}

func (r Runner) rejoinCleanStandby(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, snapshot RewindSnapshot, x RejoinRuntime, run command) (StandbyStatus, string, error) {
	var empty StandbyStatus
	if x.Observe == nil || x.Start == nil || x.Inspect == nil || x.Stop == nil || ctx.Err() != nil {
		return empty, "", ErrRewindHandoff
	}
	observe := func() (LeaderObservation, HandoffEvidence, bool) {
		now := time.Now()
		leader, proof, err := x.Observe(ctx)
		return leader, proof, err == nil && ctx.Err() == nil && leader.term == snapshot.Leader && !leader.started.Before(now) && leader.strict == (q.DCS.Workspace.Replication == "strict_sync") && leader.Ready(previous, &proof) == nil && q.ValidAt(time.Now())
	}
	leader, proof, ok := observe()
	if !ok {
		return empty, "", ErrRewindHandoff
	}
	prepared, volume, err := r.buildRewindCopy(ctx, q, previous, leader, &proof, snapshot, run, true)
	if err != nil {
		return empty, volume, err
	}
	next := CleanStandby{volume, prepared.Binding, previous.Seat, snapshot.Leader}
	old := previous.Scope + "-data-" + strings.ToLower(previous.Seat)
	offline := func() bool {
		raw, err := run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+old)
		return err == nil && len(raw) == 0
	}
	if !offline() || !detachedRewindVolume(ctx, run, volume, RewindHandoffLabel, prepared.Binding) {
		return empty, volume, ErrRewindHandoff
	}
	if _, _, ok = observe(); !ok {
		return empty, volume, ErrRewindHandoff
	}
	fail := func() (StandbyStatus, string, error) {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		if x.Stop(stop, next) != nil || !detachedRewindVolume(stop, run, volume, RewindHandoffLabel, prepared.Binding) {
			return empty, volume, ErrRewindQuarantine
		}
		return empty, volume, ErrRewindHandoff
	}
	if x.Start(ctx, next) != nil || ctx.Err() != nil {
		return fail()
	}
	status, err := x.Inspect(ctx, next)
	if err != nil || status.Standby != next || !status.InRecovery || !status.ReadOnly || !status.Streaming || !status.TLS || status.Flush == 0 || status.Replay < status.Flush || !offline() {
		return fail()
	}
	if _, _, ok = observe(); !ok {
		return fail()
	}
	return status, volume, nil
}
