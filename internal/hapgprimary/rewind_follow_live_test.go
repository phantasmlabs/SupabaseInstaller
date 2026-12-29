//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestRewindFollowerLive(t *testing.T) {
	if os.Getenv("HA_REWIND_FOLLOW_LIVE") != "1" {
		t.Skip("set HA_REWIND_FOLLOW_LIVE=1 for cached PG17")
	}
	const fixture = divergentClusters + `
mkdir -m 700 /tmp/repair /tmp/follower /tmp/rewind-upstream /tmp/rewind-follower
/bin/bash -euc "$REPAIR" repair /tmp/old /tmp/new "$system" 1 2 "$pin" /tmp/repair
hash_repair(){ find /tmp/repair -type f -exec sha256sum {} + | sort | sha256sum; }
repair_before=$(hash_repair)
/bin/bash -euc "$STAGE" stage /tmp/repair "$system" 2 /tmp/follower
cp -a /tmp/new /tmp/upstream
pg_ctl -D /tmp/upstream -l /tmp/primary.log -o "-k /tmp/rewind-upstream -p 15432 -c listen_addresses=''" -w -t 10 start || { cat /tmp/primary.log; exit 1; }
pg_ctl -D /tmp/follower -l /tmp/follow.log -w -t 15 start || { cat /tmp/follow.log; exit 1; }
primary(){ psql -XAt -v ON_ERROR_STOP=1 -h /tmp/rewind-upstream -p 15432 -d postgres -c "$1"; }
standby(){ psql -XAt -v ON_ERROR_STOP=1 -h /tmp/rewind-follower -p 15433 -d postgres -c "$1"; }
primary "insert into leader values (748)"
for i in {1..100}; do
 if test "$(standby "select pg_is_in_recovery() and to_regclass('detached') is null and exists(select from pg_stat_wal_receiver where status='streaming' and received_tli=2) and exists(select from leader where i=748)")" = t; then break; fi
 sleep 0.1
done
test "$(standby "select i from leader")" = 748 || { cat /tmp/follow.log; exit 1; }
test "$(primary "select count(*) from pg_stat_replication where application_name='rewind_follower' and state='streaming'")" = 1
test "$(standby "select pg_is_in_recovery() and to_regclass('detached') is null")" = t
if standby 'insert into leader values (749)' 2>/tmp/write-error; then exit 1; fi
grep 'read-only' /tmp/write-error
stop /tmp/follower
stop /tmp/upstream
test "$(manifest)" = "$before"
test "$(hash_repair)" = "$repair_before"
echo followed`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	raw, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--log-driver=none", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "--user", "postgres", "--cap-drop=ALL", "--env", "REPAIR="+repairRewind, "--env", "STAGE="+stageRewindFollower, "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", fixture)
	if err != nil {
		t.Fatal(err, string(raw))
	}
	t.Log(string(raw))
}
