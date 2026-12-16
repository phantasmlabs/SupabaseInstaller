//go:build integration

package hapgprimary

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

func TestRewindHandoffLive(t *testing.T) {
	if os.Getenv("HA_REWIND_HANDOFF_LIVE") != "1" {
		t.Skip("requires cached PG17")
	}
	files, err := hapki.IssuePostgres("sbi-ha-"+strings.Repeat("a", 32), time.Now().UTC().Truncate(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	for _, name := range []string{"pg-ca.crt", "pg-server.crt", "pg-server.key"} {
		input.WriteString(base64.StdEncoding.EncodeToString(files[0][name]) + "\n")
	}
	defer clear(input.Bytes())
	for _, f := range files {
		clear(f["pg-server.key"])
	}
	const bootstrap = `set -eo pipefail
umask 077
mkdir -p /run/supabase-ha/tls
for f in pg-ca.crt pg-server.crt pg-server.key; do
 read -r data
 printf %s "$data" | base64 -d >"/run/supabase-ha/tls/$f"
done
`
	const test = `
mkdir -m 700 /tmp/clean
/bin/bash -euc "$CLEAN" repair /tmp/old /tmp/new "$system" 1 2 "$pin" /tmp/clean
test -e /tmp/clean/standby.signal
cp -a /tmp/new /tmp/live
printf '%s\n' 'local all postgres peer' 'hostssl replication ha_repl 127.0.0.1/32 scram-sha-256' >/tmp/live/pg_hba.conf
pg_ctl -D /tmp/live -l /tmp/live.log -o "-k /tmp -p 5432 -c listen_addresses=127.0.0.1 -c ssl=on -c ssl_key_file=/run/supabase-ha/tls/pg-server.key -c ssl_cert_file=/run/supabase-ha/tls/pg-server.crt" -w -t 10 start || { cat /tmp/live.log; exit 1; }
primary(){ psql -XAt -v ON_ERROR_STOP=1 -h /tmp -p 5432 -d postgres -c "$1"; }
standby(){ psql -XAt -v ON_ERROR_STOP=1 -h /tmp -p 15433 -d postgres -c "$1"; }
primary "create role ha_repl login replication password 'local-fixture'"
echo 'pg-a:5432:replication:ha_repl:local-fixture' >/run/supabase-ha/pgpass
pg_ctl -D /tmp/clean -l /tmp/clean.log -o "-k /tmp -p 15433" -w -t 15 start || { cat /tmp/clean.log; exit 1; }
primary "insert into leader values (83)"
for i in {1..100}; do
 if test "$(standby "select pg_is_in_recovery() and to_regclass('detached') is null and exists(select from pg_stat_wal_receiver where status='streaming' and sender_host='pg-a' and received_tli=2) and exists(select from leader where i=83)")" = t; then break; fi
 sleep .1
done
test "$(standby "select pg_is_in_recovery() and to_regclass('detached') is null and exists(select from leader where i=83)")" = t || { cat /tmp/clean.log; exit 1; }
test "$(primary "select count(*) from pg_stat_replication join pg_stat_ssl using(pid) where application_name='pg-b' and state='streaming' and ssl")" = 1
stop /tmp/clean
stop /tmp/live
test "$(manifest)" = "$before"
echo confirmed`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	raw, err := docker(ctx, input.Bytes(), "run", "-i", "--rm", "--pull=never", "--network=none", "--add-host", "pg-a:127.0.0.1", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "--tmpfs", "/run:rw,mode=1777", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--no-healthcheck", "--user", "postgres", "--log-driver=none", "--env", "CLEAN="+repairRewind+cleanFollowerSettings("A", "B", 250), "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", bootstrap+divergentClusters+test)
	if err != nil || !bytes.HasSuffix(raw, []byte("confirmed\n")) {
		t.Fatal(err, string(raw))
	}
}
