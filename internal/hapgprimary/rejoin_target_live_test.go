//go:build integration

package hapgprimary

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

// Run with HA_LOCAL_REJOIN_LIVE=1 and HA_REJOIN_TRANSFER_IMAGE set to the
// immutable output of scripts/build-ha-primary.py. The database and transfer
// are real. The witness and leader lease in this fixture are synthetic.
func testTargetTransfer(t *testing.T, ctx context.Context, image, dir string, clone LocalRejoin, password string, sql func(string) string) {
	t.Helper()
	if !digest.MatchString(image) {
		t.Fatal("expected a pinned HA runtime image")
	}
	current := clone.Standby.Leader
	prev := current
	prev.Timeline, prev.Lease, prev.Revision, prev.Seat = 1, 10, 18, "A"
	h := HandoffEvidence{Previous: prev, Current: current, ReplayTimeline: 1, FlushLSN: 1, ReplayLSN: 1, Synchronous: true, OldWriterIsolated: true}
	o := RejoinOffer{Proof: h, DeletedAt: 19, Replay: clone.Replay, Manifest: strings.Repeat("c", 64), Standby: clone.Standby}
	l, server, client, _ := remotePair(t, prev)
	srv := RejoinTransfer{TLS: server, Manifest: o.Manifest, MaxBytes: 512 << 20, Strict: true}
	dst := srv
	dst.TLS = client
	transfer, end := context.WithCancel(ctx)
	defer end()
	done := make(chan error, 1)
	go func() {
		done <- srv.serve(transfer, l, o, func(c context.Context, w io.Writer) error { return archiveVolume(c, image, o.Standby, nil, w) })
	}()
	var pin CleanStandby
	var importErr error
	got, err := dst.Pull(transfer, func(c context.Context, offer RejoinOffer, r io.Reader) error {
		pin, importErr = (Runner{Image: image}).ImportRejoin(c, offer, r)
		return importErr
	})
	end()
	serveErr := <-done
	if pin.Volume != "" {
		defer docker(context.Background(), nil, "volume", "rm", pin.Volume)
	}
	if err != nil || got != o || !importedSeat(pin, h) || pin.Volume == o.Standby.Volume {
		t.Fatal("mTLS handoff", err, importErr, serveErr)
	}
	q := sample(t)
	q.Password = password
	q.SystemID = current.SystemID
	w := &q.DCS.Workspace
	w.Scope, w.ServerID, w.MaxConnections = current.Scope, strings.TrimPrefix(current.Scope, "sbi-ha-"), 100
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	q.DCS.Trust.Scope, q.DCS.Trust.ServerID = w.Scope, w.ServerID
	cfg, err := lockedSeatConfig(q)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(cfg)
	payload := append([]byte(strings.Repeat("1", 64)), cfg...)
	defer clear(payload)
	sql("insert into rejoin_marker values(48)")
	// Exercise the exact setup and derive the new receiver's pgpass and DSN
	// with the pinned Patroni runtime. No remote SQL impersonation is needed.
	raw, err := docker(ctx, payload, "run", "--rm", "-i", "--pull=never", "--network", current.Scope, "--tmpfs", "/run/supabase-ha:mode=0700", "--mount", "type=volume,src="+pin.Volume+",dst=/var/lib/postgresql/data,volume-nocopy", "--mount", "type=bind,src="+filepath.Join(dir, "pg-ca.crt")+",dst=/source/pg-ca.crt,readonly", "--entrypoint", "/bin/bash", image, "-euc", seatLoad+"\n"+seatStart+targetTestStart, "receiver", current.SystemID)
	if err != nil || !strings.Contains(string(raw), "replayed") {
		t.Fatalf("target startup: %v %q", err, raw)
	}
	t.Logf("mTLS transfer restored a new offline PG17 volume and replayed the post-transfer marker on timeline %d", current.Timeline)
}

const targetTestStart = `
run=/run/supabase-ha
mkdir -p "$run/tls" /var/run/postgresql
install -m 0600 /source/pg-ca.crt "$run/tls/pg-ca.crt"
chown -R postgres:postgres "$run" /var/run/postgresql
test "$(LC_ALL=C pg_controldata "$PGDATA" | awk -F ': *' '/^Database system identifier:/ {print $2}')" = "$1"
su-exec postgres python3 - <<'PY'
from patroni.postgresql.config import ConfigHandler
from types import SimpleNamespace
import json, os
cfg=json.load(open('/run/supabase-ha/patroni.json'))
p=cfg['postgresql']
assert cfg['name']=='pg-a' and p['pre_promote']=='/bin/false'
auth=p['authentication']['replication']
params=dict(host='pg-b',port=5432,application_name='pg-a',user=auth['username'],password=auth['password'],sslmode=auth['sslmode'],sslrootcert=auth['sslrootcert'])
handler=ConfigHandler.__new__(ConfigHandler)
handler._pgpass=p['pgpass']
handler._postgresql=SimpleNamespace(major_version=170000)
params['passfile']=handler.write_pgpass(params)['PGPASSFILE']
with open(os.environ['PGDATA']+'/postgresql.conf','w') as conf:
    print("listen_addresses=''\nmax_connections=100\nwal_log_hints=on\nunix_socket_directories='/var/run/postgresql'",file=conf)
    print("primary_conninfo = '"+handler.format_dsn(params)+"'",file=conf)
PY
su-exec postgres pg_ctl -D "$PGDATA" -l /tmp/target.log -w -t 15 start
trap 'su-exec postgres pg_ctl -D "$PGDATA" -m fast -w stop' EXIT
for i in {1..60};do
 if test "$(su-exec postgres psql -h /var/run/postgresql -U supabase_admin -d postgres -XqAtw -c "SELECT count(*) FROM rejoin_marker WHERE pg_is_in_recovery() AND EXISTS(SELECT FROM pg_stat_wal_receiver WHERE status='streaming' AND received_tli=2 AND sender_host='pg-b' AND conninfo LIKE '%sslmode=verify-full%')")" = 2;then
 echo replayed
 exit 0
 fi
 sleep .2
done
exit 1`
