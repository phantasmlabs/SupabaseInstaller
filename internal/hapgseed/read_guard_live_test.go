//go:build integration

package hapgseed

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

// Use one container with no external networking. Two disposable PostgreSQL
// processes stream over the container's TLS loopback using the production CA
// format. Fake clock and SQL mocks would miss hot-standby permission failures.
func TestLiveReadGuard(t *testing.T) {
	image := os.Getenv("HA_PG_SEED_IMAGE")
	if image == "" {
		t.Skip("supply cached HA_PG_SEED_IMAGE")
	}
	if !immutable.MatchString(image) {
		t.Fatal("expected local image ID")
	}
	certs, err := hapki.IssuePostgres(sample(t).DCS.Trust.Scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var input strings.Builder
	for _, name := range []string{"pg-ca.crt", "pg-server.crt", "pg-server.key"} {
		input.WriteString(base64.StdEncoding.EncodeToString(certs[0][name]))
		input.WriteByte('\n')
	}
	input.WriteString(readGuard + "\n" + readGuard)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "--network=none", "--pull=never",
		"--log-driver=none", "--user", "postgres", "--entrypoint", "/usr/bin/timeout", image,
		"80", "/bin/bash", "-c", readGuardScript)
	cmd.Stdin = strings.NewReader(input.String())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "read guard passed") {
		t.Fatalf("replica admission: %v: %s", err, out)
	}
}

const readGuardScript = `set -euo pipefail
umask 077
cd "$(mktemp -d)"
for file in ca.crt server.crt server.key; do
  read -r data
  printf %s "$data" | base64 -d >"$file"
done
export PGUSER=supabase_admin PGDATABASE=postgres PGHOST=$PWD
initdb -D a -U "$PGUSER" --auth=trust --no-locale >/dev/null
cat >>a/postgresql.conf <<CONF
listen_addresses = '127.0.0.1'
unix_socket_directories = '$PWD'
ssl = on
ssl_cert_file = '$PWD/server.crt'
ssl_key_file = '$PWD/server.key'
shared_buffers = '16MB'
wal_sender_timeout = '60s'
CONF
trap 'pg_ctl -D b -m immediate stop >/dev/null 2>&1 || true; pg_ctl -D a -m immediate stop >/dev/null 2>&1 || true' EXIT
pg_ctl -D a -l a.log -w start </dev/null
sql(){ psql -XAtqw -v ON_ERROR_STOP=1 -v VERBOSITY=verbose -p "$1" "${@:2}"; }
sql 5432 -c 'CREATE ROLE anon; CREATE ROLE authenticated; CREATE ROLE service_role; CREATE TABLE items(i int, body text);'
sql 5432
request(){
  sql "$1" -c "BEGIN READ ONLY; SET LOCAL ROLE anon; SET LOCAL request.method='${2:-GET}'; SELECT sbi_read_guard.require_fresh_replica(); SELECT public.sbi_replica_health(); COMMIT;"
}
denied(){
  if request "$@" >out 2>err; then echo "unexpected admission $*" >&2; exit 1; fi
  grep -q PT503 err || { cat err; exit 1; }
}
ready(){
  for i in {1..50}; do
    if request 5433 >out 2>err && grep -qx t out; then return 0; fi
    sleep .1
  done
  cat err
  sql 5433 -c 'select status, sender_host, sender_port, last_msg_send_time, last_msg_receipt_time, flushed_lsn, latest_end_lsn, pg_last_wal_replay_lsn() from pg_stat_wal_receiver'
  exit 1
}
denied 5432
pg_basebackup -D b -X stream -c fast
touch b/standby.signal
cat >>b/postgresql.conf <<CONF
port=5433
primary_conninfo='host=pg-a hostaddr=127.0.0.1 port=5432 user=supabase_admin sslmode=verify-full sslrootcert=$PWD/ca.crt'
CONF
pg_ctl -D b -l b.log -w start
sql 5432 -c "insert into items values(1,'fresh')"
ready
request 5433 HEAD
denied 5433 POST
sql 5433 -c 'select pg_wal_replay_pause()'
denied 5433
sql 5433 -c 'select pg_wal_replay_resume()'
sql 5432 -c "insert into items values(2,'resumed')"
ready
# Silence alone must expire a previously good sample even while streaming.
sleep 6
test "$(sql 5433 -c 'select status from pg_stat_wal_receiver')" = streaming
denied 5433
sql 5432 -c "insert into items values(3,'fresh again')"
ready
# Delay one commit, then send enough WAL behind it to exceed the replay
# budget while the receiver and both clocks remain fresh.
sql 5433 -c "ALTER SYSTEM SET recovery_min_apply_delay='30s'"
pg_ctl -D b reload
sleep .5
sql 5432 -c "insert into items values(4,'delayed')"
sleep 6
sql 5432 -c "insert into items values(4,'still delayed')"
sleep .3
test "$(sql 5433 -c "select pg_wal_lsn_diff(flushed_lsn,pg_last_wal_replay_lsn()) between 1 and 262144 and last_msg_receipt_time > now() - interval '5 seconds' from pg_stat_wal_receiver")" = t
denied 5433
sql 5432 -c "insert into items select i,md5(i::text) from generate_series(5,20000) i"
for i in {1..30}; do
  test "$(sql 5433 -c 'select pg_wal_lsn_diff(pg_last_wal_receive_lsn(),pg_last_wal_replay_lsn()) > 262144')" = t && break
  sleep .1
done
test "$(sql 5433 -c 'select pg_wal_lsn_diff(pg_last_wal_receive_lsn(),pg_last_wal_replay_lsn()) > 262144')" = t
denied 5433
sql 5433 -c 'ALTER SYSTEM RESET recovery_min_apply_delay'
pg_ctl -D b reload
sql 5432 -c "insert into items values(20001,'caught up')"
ready
pg_ctl -D a -m fast -w stop
denied 5433
pg_ctl -D b -w promote
denied 5433
echo 'read guard passed'
`
