package hapgprimary

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

const localRejoinOwner = "io.supabase-manager.ha.rejoin"

// LocalRejoin represents a read-only replacement, not a voting Patroni
// member. JoinPatroni can attach it as a locked replica. Keep Volume quarantined
// on failure. A failed transfer never authorizes reusing the old data.
type LocalRejoin struct {
	StandbyStatus
	ContainerID string
	node        member
	pin         CleanStandby
	source      member
	sourceID    string
	joined      *localSeat
}

// RejoinLocal clones from the promoted writer into a new volume under the
// caller's exclusive workspace/maintenance lock. The trusted callback must
// confirm continued isolation of the prior term. Do not release that fence.
func (r Runner) RejoinLocal(ctx context.Context, q contracts.HASwitchRequest, proof HandoffEvidence, isolated func(context.Context, HandoffEvidence) error) (LocalRejoin, error) {
	return r.rejoinLocal(ctx, q, proof, isolated, func(_ context.Context, fn func() error) error { return fn() }, "")
}

// For a distributed takeover, take the workspace lock for each guarded
// source access only. The long base backup runs in a unique detached
// volume, so it need not block renewal of the new leader's write permit.
func (r Runner) rejoinLocal(ctx context.Context, q contracts.HASwitchRequest, proof HandoffEvidence, isolated func(context.Context, HandoffEvidence) error, own WriterPinCheck, expected string) (LocalRejoin, error) {
	var result LocalRejoin
	w := q.DCS.Workspace
	if isolated == nil || proof.Previous.Seat == proof.Current.Seat || proof.Current.ValidateHandoff(proof.Previous, &proof, w.Replication == "strict_sync") != nil || proof.Current.Scope != w.Scope || proof.Current.Seat != w.Seat || proof.Current.SystemID != q.SystemID || q.Action != "ready" || q.Leader != w.Seat || !q.ValidAt(time.Now()) {
		return result, ErrRewindHandoff
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	source := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	if w.Seat != "A" {
		source.asStandby(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	}
	if a := r.Replacement; a != nil {
		if !a.ValidFor(q) || expected != "" && expected != a.ContainerID {
			return result, ErrRewindHandoff
		}
		source = a.replacementMember(r, q)
		expected = a.ContainerID
	}
	var id string
	var credential []byte
	defer func() { clear(credential) }()
	check := func(fetch bool) bool {
		sample, stop := context.WithTimeout(ctx, leaderLifetime)
		defer stop()
		checked := false
		err := own(sample, func() error {
			if sample.Err() != nil || isolated(sample, proof) != nil {
				return ErrOldWriter
			}
			live, e := r.observeLeader(sample, q, func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
				if len(args) >= 3 && args[0] == "container" && args[1] == "exec" && (expected != "" && args[2] != expected || id != "" && args[2] != id) {
					return nil, ErrLeadershipUnknown
				}
				return docker(ctx, in, args...)
			})
			if e != nil || live.term != proof.Current || live.Ready(proof.Previous, &proof) != nil {
				return ErrLeadershipUnknown
			}
			if fetch {
				id, e = source.runningID(sample, docker)
				if e != nil || expected != "" && id != expected {
					return ErrLeadershipUnknown
				}
				credential, e = docker(sample, nil, "container", "exec", id, "python3", "-c", `import json, sys
with open('/run/supabase-ha/patroni.json') as f:
    auth=json.load(f)['postgresql']['authentication']['replication']
if auth['username'] != 'ha_repl': sys.exit(1)
sys.stdout.write(auth['password'])`)
				if e != nil {
					return ErrRewindHandoff
				}
			}
			checked = true
			return nil
		})
		return err == nil && checked && sample.Err() == nil
	}
	guard := func() bool { return check(false) }
	if !check(true) || !guard() {
		return result, ErrRewindHandoff
	}
	var err error
	result, err = cloneLocal(ctx, source, proof.Previous.Seat, proof.Current, w.MaxConnections, credential, guard)
	result.source, result.sourceID = source, id
	return result, err
}

func cloneLocal(ctx context.Context, source member, seat string, term LeaderTerm, limit int, credential []byte, guard func() bool) (LocalRejoin, error) {
	var result LocalRejoin
	var key [32]byte
	defer clear(key[:])
	n, err := base64.RawURLEncoding.Strict().Decode(key[:], credential[:min(len(credential), 43)])
	if err != nil || n != 32 || len(credential) != 43 || !guard() {
		return result, ErrRewindHandoff
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	alias := fmt.Sprintf("rejoin-%s-%x", strings.ToLower(seat), nonce)
	volume := source.scope + "-" + alias + "-data"
	label := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%v", source.label, volume, term))))
	result.Standby = CleanStandby{Volume: volume, Binding: label, Seat: seat, Leader: term}
	result.pin = result.Standby
	m := member{name: source.scope + "-" + alias, alias: alias, scope: source.scope, image: source.image, owner: localRejoinOwner, label: label, network: source.network}
	m.mounts = []mount{{"volume", volume, "/var/lib/postgresql/data", false}, source.mounts[len(source.mounts)-1]}
	settings := strings.Replace(cleanFollowerSettings(term.Seat, seat, limit), "application_name=pg-"+strings.ToLower(seat), "application_name="+alias, 1)
	m.args = []string{"-euc", localCloneScript, "rejoin", source.alias, term.SystemID, settings, alias, fmt.Sprint(term.Timeline)}
	result.node = m
	raw, err := docker(ctx, nil, "volume", "create", "--driver", "local", "--label", localRejoinOwner+"="+label, volume)
	if err != nil || string(raw) != volume+"\n" || !detachedRewindVolume(ctx, docker, volume, localRejoinOwner, label) || !guard() {
		return result, ErrRewindHandoff
	}
	raw, err = docker(ctx, nil, m.create()...)
	result.ContainerID = strings.TrimSpace(string(raw))
	if err != nil || !dockerID.MatchString(result.ContainerID) {
		return result, ErrRewindQuarantine
	}
	fail := func() (LocalRejoin, error) {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		if result.Stop(stop) != nil {
			return result, ErrRewindQuarantine
		}
		return result, ErrRewindHandoff
	}
	if _, err = docker(ctx, nil, "container", "start", result.ContainerID); err != nil {
		return fail()
	}
	if id, err := m.runningID(ctx, docker); err != nil || id != result.ContainerID || !guard() {
		return fail()
	}
	if _, err = docker(ctx, credential, "container", "exec", "-i", result.ContainerID, "/bin/bash", "-euc", localPassScript, "pass", source.alias); err != nil {
		return fail()
	}
	if err = result.Verify(ctx, guard); err != nil {
		return fail()
	}
	return result, nil
}

// Stop only removes the exact pinned container. Volume cleanup is separate.
func (c LocalRejoin) Stop(ctx context.Context) error {
	m, id := c.node, c.ContainerID
	if c.Standby != c.pin || !dockerID.MatchString(id) || m.owner != localRejoinOwner {
		return ErrRewindQuarantine
	}
	seen, ok := m.inspect(ctx, docker, id)
	if !ok || !m.matches(seen) {
		return ErrRewindQuarantine
	}
	if seen.State.Running {
		if _, err := docker(ctx, nil, "container", "stop", "--time", "20", id); err != nil {
			return ErrRewindQuarantine
		}
	}
	if _, err := docker(ctx, nil, "container", "rm", id); err != nil || !detachedRewindVolume(ctx, docker, c.Standby.Volume, localRejoinOwner, m.label) {
		return ErrRewindQuarantine
	}
	return nil
}

// Verify samples the source's WAL position before waiting for the same
// follower to replay it. A stale role or fence invalidates the observation.
func (c *LocalRejoin) Verify(ctx context.Context, guard func() bool) error {
	c.StandbyStatus = StandbyStatus{Standby: c.Standby}
	if c.Standby != c.pin || guard == nil || c.node.owner != localRejoinOwner || !guard() {
		return ErrRewindHandoff
	}
	id, err := c.node.runningID(ctx, docker)
	if err != nil || id != c.ContainerID {
		return ErrRewindHandoff
	}
	if c.joined != nil {
		return c.verifySeat(ctx, guard)
	}
	raw, err := docker(ctx, nil, "container", "exec", id, "su-exec", "postgres", "/bin/bash", "-euc", localStreamCheck, "verify", c.node.args[3], c.Standby.Leader.SystemID, fmt.Sprint(c.Standby.Leader.Timeline))
	if err != nil || len(raw) > 64 || !guard() {
		return ErrRewindHandoff
	}
	a, b, ok := strings.Cut(strings.TrimSuffix(string(raw), "\n"), "|")
	flush, e1 := parseLSN(a)
	replay, e2 := parseLSN(b)
	if !ok || e1 != nil || e2 != nil || flush == 0 || replay < flush {
		return ErrRewindHandoff
	}
	c.StandbyStatus = StandbyStatus{Standby: c.Standby, InRecovery: true, ReadOnly: true, Streaming: true, TLS: true, Flush: flush, Replay: replay}
	return nil
}

const localPassScript = `umask 077
cd /run/supabase-ha
test ! -e pgpass
printf '%s:5432:replication:ha_repl:' "$1" >pending
cat >> pending
echo >> pending
chown postgres:postgres pending
mv pending pgpass`

const localCloneScript = `set -o pipefail
umask 077
export LC_ALL=C
dst=/var/lib/postgresql/data
test -z "$(ls -A "$dst")"
run=/run/supabase-ha
mkdir -p "$run/tls" /var/run/postgresql
install -o postgres -g postgres -m 0600 /source/pg-ca.crt "$run/tls/pg-ca.crt"
chown postgres:postgres "$run" "$run/tls" "$dst" /var/run/postgresql
chmod 0700 "$dst"
until test -s "$run/pgpass"; do test "$SECONDS" -lt 45; sleep .1; done
exec su-exec postgres /bin/bash -euc '
export LC_ALL=C PGCONNECT_TIMEOUT=5 PGSSLROOTCERT=/run/supabase-ha/tls/pg-ca.crt PGSSLMODE=verify-full PGPASSFILE=/run/supabase-ha/pgpass
dst=/var/lib/postgresql/data
identity=$(psql -XqAtw -v ON_ERROR_STOP=1 -d "host=$1 port=5432 user=ha_repl dbname=replication replication=true" -c IDENTIFY_SYSTEM)
[[ "$identity" == "$2|$5|"* ]]
timeout 90 pg_basebackup --host="$1" --port=5432 --username=ha_repl --no-password --pgdata="$dst" --wal-method=stream --checkpoint=fast --no-clean
test "$(cat "$dst/PG_VERSION")" = 17
test -z "$(ls -A "$dst/pg_tblspc")"
test -z "$(find "$dst" -type l -print -quit)"
test ! -e "$dst/recovery.signal"
test ! -e "$dst/postmaster.pid"
export dst
/bin/bash -euc "$3" configure "$@"
exec postgres -D "$dst"
' clone "$@"`

const localStreamCheck = `export PGCONNECT_TIMEOUT=5 PGSSLROOTCERT=/run/supabase-ha/tls/pg-ca.crt PGSSLMODE=verify-full PGPASSFILE=/run/supabase-ha/pgpass
for i in {1..500}; do
 if test -S /var/run/postgresql/.s.PGSQL.5432; then break; fi
 sleep .2
done
identity=$(psql -XqAtw -v ON_ERROR_STOP=1 -d "host=$1 port=5432 user=ha_repl dbname=replication replication=true" -c IDENTIFY_SYSTEM)
[[ "$identity" == "$2|$3|"* ]]
IFS="|" read -r sid timeline flush rest <<<"$identity"
[[ "$flush" =~ ^[A-F0-9]{1,8}/[A-F0-9]{1,8}$ ]]
for i in {1..80}; do
 if replay=$(psql -XqAtw -h /var/run/postgresql -U supabase_admin -d postgres -v ON_ERROR_STOP=1 -c "
 SELECT pg_last_wal_replay_lsn() FROM pg_stat_wal_receiver
 WHERE pg_is_in_recovery() AND current_setting('transaction_read_only')='on'
 AND current_setting('listen_addresses')='' AND pg_get_wal_replay_pause_state()='not paused'
 AND (pg_control_system()).system_identifier::text='$2' AND received_tli=$3
 AND sender_host='$1' AND sender_port=5432 AND status='streaming'
 AND conninfo LIKE '%sslmode=verify-full%' AND pg_last_wal_replay_lsn()>='$flush'::pg_lsn") && test -n "$replay"; then
 printf '%s|%s\n' "$flush" "$replay"
 exit 0
 fi
 sleep .25
done
exit 1`
