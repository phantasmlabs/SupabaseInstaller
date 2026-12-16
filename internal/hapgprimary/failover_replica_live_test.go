//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"testing"
	"time"
)

// Exercise the exact SQL used by the Agent on real PG17. The isolated
// fixture deliberately substitutes Unix sockets for the production TLS path.
func TestReplicaSampleDocker(t *testing.T) {
	if os.Getenv("HA_REPLICA_SAMPLE_LIVE") != "1" {
		t.Skip("requires cached PG17")
	}
	const script = `set -euo pipefail
export LC_ALL=C
initdb -D /tmp/source --auth=trust --no-locale -U postgres >/dev/null
pg_ctl -D /tmp/source -l /tmp/src.log -o "-k /tmp -p 15432 -c listen_addresses=''" -w -t 15 start
pg_basebackup -R -D /tmp/replica -h /tmp -p 15432
pg_ctl -D /tmp/replica -l /tmp/dst.log -o "-k /tmp -p 15433 -c listen_addresses=''" -w -t 15 start
sample(){ psql -XAt -v ON_ERROR_STOP=1 -h /tmp -p 15433 -d postgres -c "$QUERY"; }
for i in {1..80};do
 line=$(sample)
 if [[ "$line" == *"|t|on|f|not paused|1|"*"|streaming|1|"* ]];then break;fi
 sleep .1
done
[[ "$line" == *"|t|on|f|not paused|1|"*"|streaming|1|"* ]]
lsn=$(cut -d '|' -f7 <<<"$line")
test "$lsn" -gt 0
psql -XAt -v ON_ERROR_STOP=1 -h /tmp -p 15432 -d postgres -c 'create table marker(i int);insert into marker values (2)' >/dev/null
for i in {1..80};do
 test "$(sample|cut -d '|' -f7)" -gt "$lsn" && break
 sleep .1
done
test "$(sample|cut -d '|' -f7)" -gt "$lsn"
pg_ctl -D /tmp/source -m fast -w -t 10 stop
for i in {1..80};do
 line=$(sample)
 [[ "$line" == *"|t|on|f|not paused|1|"*"|||||" ]] && break
 sleep .1
done
[[ "$line" == *"|t|on|f|not paused|1|"*"|||||" ]]
psql -XAt -v ON_ERROR_STOP=1 -h /tmp -p 15433 -d postgres -c 'select pg_wal_replay_pause()' >/dev/null
[[ "$(sample)" != *"|not paused|"* ]]
pg_ctl -D /tmp/replica -m fast -w -t 10 stop`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--log-driver=none", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "--user", "postgres", "--cap-drop=ALL", "--env", "QUERY="+replicaQuery, "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", script)
	if err != nil {
		t.Fatal(err, string(out))
	}
}
