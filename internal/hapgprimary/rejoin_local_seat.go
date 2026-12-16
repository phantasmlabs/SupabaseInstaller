package hapgprimary

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// A separate etcd lease and PostgreSQL boot identify the replacement. It
// never inherits the old writer's volume, startup configuration or lease.
type localSeat struct {
	dcs                            EtcdVacancyObserver
	revision, lease, boot, created int64
	minReplay                      uint64
	original                       *LocalFence
	request                        contracts.HASwitchRequest
	candidate                      *ReplicaPin
	target                         *targetAuthority
}

func (s *localSeat) member(ctx context.Context, present bool) bool {
	if s.target != nil {
		return s.target.member(ctx, s, present)
	}
	tr := s.dcs.transport()
	defer tr.CloseIdleConnections()
	_, rows, err := s.dcs.read(ctx, tr, []dcsOp{{dcsRange{Key: []byte("/service/" + s.dcs.Previous.Scope + "/members/pg-a")}}})
	return err == nil && len(rows) == 1 && s.check(rows[0], present)
}
func (s *localSeat) check(row dcsRead, present bool) bool {
	if row.More {
		return false
	}
	if !present {
		return row.Count == 0 && len(row.KVs) == 0 && s.lease == 0
	}
	if row.Count != 1 || len(row.KVs) != 1 {
		return false
	}
	kv := row.KVs[0]
	var status struct {
		Role string
		Tags struct{ Nofailover, Noloadbalance bool }
	}
	if kv.Lease <= 0 || kv.Created <= s.revision || json.Unmarshal(kv.Value, &status) != nil || status.Role != "replica" || !status.Tags.Nofailover || !status.Tags.Noloadbalance {
		return false
	}
	if s.lease != 0 && (s.lease != kv.Lease || s.created != kv.Created) {
		return false
	}
	s.lease, s.created = kv.Lease, kv.Created
	return true
}

func lockedSeatConfig(q contracts.HAPrimaryRequest) ([]byte, error) {
	if !q.ValidAt(time.Now()) || q.Action != "start" {
		return nil, ErrRewindHandoff
	}
	return restrictedConfig(q)
}

func restrictedConfig(q contracts.HAPrimaryRequest) ([]byte, error) {
	raw, err := config(q)
	defer clear(raw)
	var cfg map[string]any
	if err != nil || json.Unmarshal(raw, &cfg) != nil {
		return nil, ErrRewindHandoff
	}
	cfg["tags"] = map[string]bool{"nofailover": true, "noloadbalance": true}
	pg := cfg["postgresql"].(map[string]any)
	pg["pre_promote"] = "/bin/false"
	pg["remove_data_directory_on_rewind_failure"] = false
	pg["remove_data_directory_on_diverged_timelines"] = false
	return json.Marshal(cfg)
}

// JoinPatroni runs under the same exclusive ownership as RejoinLocal. It
// consumes the shadow container only after checking the leader, live stream,
// absent member key and original fence. No client or election rights follow.
func (c *LocalRejoin) JoinPatroni(ctx context.Context, oldRunner Runner, a, q contracts.HASwitchRequest, fence *LocalFence, h HandoffEvidence, guard func(context.Context, HandoffEvidence) error) error {
	if c == nil || c.joined != nil || fence == nil || guard == nil || !h.OldWriterIsolated || h.Current.Seat == "A" || h.Previous.Seat != "A" || h.Previous != fence.Previous() || h.Current != c.pin.Leader || c.pin.Seat != "A" || c.Standby != c.pin || c.source.owner != standbyOwner || !dockerID.MatchString(c.sourceID) || a.Action != "ready" || q.Action != "ready" || a.Leader != "A" || q.Leader != h.Current.Seat || a.DCS.Workspace.Seat != "A" || q.DCS.Workspace.Seat != q.Leader || a.PrimaryID != q.PrimaryID || a.DCS.ID != q.DCS.ID || a.SeedID != q.SeedID || a.SystemID != q.SystemID || q.SystemID != h.Current.SystemID || a.DCS.Workspace.ManifestSHA256 != q.DCS.Workspace.ManifestSHA256 || h.Current.ValidateHandoff(h.Previous, &h, a.DCS.Workspace.Replication == "strict_sync") != nil {
		return ErrRewindHandoff
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	valid := func() bool {
		return ctx.Err() == nil && a.ValidAt(time.Now()) && q.ValidAt(time.Now()) && guard(ctx, h) == nil
	}
	if !valid() {
		return ErrRewindHandoff
	}
	req := contracts.HAPrimaryRequest{ID: a.PrimaryID, SeedID: a.SeedID, SystemID: a.SystemID, DCS: a.DCS, Action: "start"}
	m := oldRunner.member(req)
	if m.label != fence.member.label || m.image != fence.member.image || m.image != c.node.image || m.scope != c.node.scope || m.scope != h.Current.Scope || c.Verify(ctx, valid) != nil {
		return ErrRewindHandoff
	}
	seat := &localSeat{original: fence, request: a, dcs: fence.dcs, revision: h.Current.Revision, minReplay: c.Replay}
	id, err := c.source.runningID(ctx, docker)
	if err != nil || id != c.sourceID || !seat.member(ctx, false) {
		return ErrRewindHandoff
	}
	binding := standbyBinding(contracts.HAStandbyRequest{DCS: q.DCS, SeedID: q.SeedID, SystemID: q.SystemID})
	secrets, err := docker(ctx, nil, "container", "exec", id, "/bin/bash", "-euc", seatExport, "export", binding, q.SystemID)
	defer clear(secrets)
	if err != nil || len(secrets) != 107 || !contracts.ValidHARootKey(secrets[:64]) {
		return ErrRewindHandoff
	}
	req.Password = string(secrets[64:])
	cfg, err := lockedSeatConfig(req)
	defer clear(cfg)
	if err != nil || !valid() || !seat.member(ctx, false) {
		return ErrRewindHandoff
	}
	if err = c.Stop(ctx); err != nil {
		return err
	}
	c.StandbyStatus = StandbyStatus{Standby: c.pin}
	c.ContainerID = ""
	m.name = c.node.name + "-member"
	return c.startSeat(ctx, m, seat, secrets[:64], cfg, valid)
}

func (c *LocalRejoin) startSeat(ctx context.Context, m member, seat *localSeat, rootKey, cfg []byte, valid func() bool) error {
	m.owner, m.label = localRejoinOwner, c.pin.Binding
	m.mounts = append([]mount{{"volume", c.pin.Volume, "/var/lib/postgresql/data", false}}, m.mounts[2:]...)
	m.args = []string{"-euc", seatStart + startScript, "member", c.pin.Leader.SystemID}
	if !valid() || !seat.member(ctx, false) || !detachedRewindVolume(ctx, docker, c.pin.Volume, localRejoinOwner, c.pin.Binding) || !m.environment(ctx, docker) || m.network != c.node.network {
		return ErrRewindHandoff
	}
	raw, err := docker(ctx, nil, m.create()...)
	c.node, c.ContainerID, c.joined = m, strings.TrimSpace(string(raw)), seat
	if err != nil || !dockerID.MatchString(c.ContainerID) {
		return ErrRewindQuarantine
	}
	fail := func() error {
		stop, end := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer end()
		if c.Stop(stop) != nil {
			return ErrRewindQuarantine
		}
		c.ContainerID = ""
		return ErrRewindHandoff
	}
	if _, err = docker(ctx, nil, "container", "start", c.ContainerID); err != nil {
		return fail()
	}
	if id, err := m.runningID(ctx, docker); err != nil || id != c.ContainerID || !valid() || !seat.member(ctx, false) {
		return fail()
	}
	payload := make([]byte, 0, len(rootKey)+len(cfg))
	payload = append(append(payload, rootKey...), cfg...)
	defer clear(payload)
	if _, err = docker(ctx, payload, "container", "exec", "-i", c.ContainerID, "/bin/bash", "-euc", seatLoad); err != nil {
		return fail()
	}
	for ctx.Err() == nil {
		if !valid() {
			break
		}
		if seat.member(ctx, true) && c.Verify(ctx, valid) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return fail()
}

func (c *LocalRejoin) verifySeat(ctx context.Context, guard func() bool) error {
	term, s := c.pin.Leader, c.joined
	if s.target != nil {
		return c.verifyTarget(ctx, guard)
	}
	id, err := c.source.runningID(ctx, docker)
	if err != nil || id != c.sourceID {
		return ErrRewindHandoff
	}
	flushRaw, err := docker(ctx, nil, "container", "exec", id, "python3", "-c", seatFlush)
	if err != nil || len(flushRaw) > 32 {
		return ErrRewindHandoff
	}
	flush, err := parseLSN(strings.TrimSpace(string(flushRaw)))
	if err != nil || flush < s.minReplay {
		return ErrRewindHandoff
	}
	raw, err := docker(ctx, nil, "container", "exec", c.ContainerID, "python3", "-c", replicaScript+"\n"+seatCheck, term.SystemID, "pg-a", term.Scope, "pg-"+strings.ToLower(term.Seat), fmt.Sprint(term.Timeline), fmt.Sprint(term.Cluster), fmt.Sprint(term.Revision), fmt.Sprint(term.Lease), "pin")
	var row struct {
		Started  int64
		Replay   uint64
		Eligible bool
	}
	if err != nil || len(raw) > 256 || json.Unmarshal(raw, &row) != nil || row.Started <= 0 || row.Eligible || row.Replay < flush || s.boot != 0 && s.boot != row.Started || !s.member(ctx, true) || !guard() {
		return ErrRewindHandoff
	}
	c.StandbyStatus = StandbyStatus{Standby: c.pin, InRecovery: true, ReadOnly: true, TLS: true, Streaming: true, Flush: flush, Replay: row.Replay}
	s.minReplay, s.boot = row.Replay, row.Started
	return nil
}

const seatCheck = `
require(cfg["postgresql"]["pre_promote"]=="/bin/false")
require(cfg["tags"]=={"nofailover":True,"noloadbalance":True})
require(eligible is False and sync_allowed is True and quorum(scope, source)==term)
`
const seatExport = `cd /standby-config
test -f pgsodium_root.key && test ! -L pgsodium_root.key || exit 1
test -f .ha-standby && test ! -L .ha-standby || exit 1
test "$(cat .ha-standby)" = "$1 $2 $(sha256sum /standby-config/pgsodium_root.key)"
cat pgsodium_root.key
python3 -c 'import json,sys;sys.stdout.write(json.load(open("/run/supabase-ha/patroni.json"))["postgresql"]["authentication"]["superuser"]["password"])'`

const seatLoad = `set -o pipefail
umask 077
cd /run/supabase-ha
test ! -e patroni.json
IFS= read -r -N 64 key
printf %s "$key" >root.key
test "$(wc -c <root.key)" -eq 64
cat >pending
test -s pending
mv pending patroni.json`

const seatStart = `set -o pipefail
test "$PGDATA" = /var/lib/postgresql/data
test -f "$PGDATA/standby.signal"
test ! -e "$PGDATA/recovery.signal"
test -z "$(find "$PGDATA" -type l -print -quit)"
LC_ALL=C pg_controldata "$PGDATA" | grep -E '^Database cluster state: +shut down in recovery$' >/dev/null
until test -s /run/supabase-ha/patroni.json; do test "$SECONDS" -lt 25; sleep .1; done
install -m 0600 -o postgres -g postgres /run/supabase-ha/root.key /run/supabase-ha/pgsodium_root.key
ln -sf /run/supabase-ha/pgsodium_root.key /etc/postgresql-custom/pgsodium_root.key
for file in postgresql.conf postgresql.base.conf postgresql.auto.conf; do
  install -m 0600 -o postgres -g postgres /dev/null "$PGDATA/$file"
done
`

const seatFlush = `import json,psycopg2
with open('/run/supabase-ha/patroni.json') as f:
    auth=json.load(f)['postgresql']['authentication']['superuser']
with psycopg2.connect(host='/var/run/postgresql', dbname='postgres',user=auth['username'],password=auth['password'],connect_timeout=2,options='-c statement_timeout=2000') as conn, conn.cursor() as cur:
    cur.execute("SELECT pg_current_wal_flush_lsn() WHERE NOT pg_is_in_recovery() AND EXISTS (SELECT 1 FROM pg_stat_replication r JOIN pg_stat_ssl s USING(pid) WHERE s.ssl AND r.usename='ha_repl' AND r.application_name='pg-a' AND r.state='streaming')")
    print(cur.fetchone()[0])`
