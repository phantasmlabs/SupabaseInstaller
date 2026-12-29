//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"testing"
	"time"
)

// Only this ephemeral fixture starts the repaired copy. No external volumes,
// sockets or network are mounted. Both original file manifests must survive.
func TestRewindRepairLive(t *testing.T) {
	if os.Getenv("HA_REWIND_REPAIR_LIVE") != "1" {
		t.Skip("set HA_REWIND_REPAIR_LIVE=1 for cached PG17")
	}
	const fixture = `set -euo pipefail
su-exec postgres /bin/bash -euc "$FIXTURE"
mkdir /tmp/repaired
(
 set -- /tmp/repaired "$REPAIR" /tmp/old /tmp/new "$(cat /tmp/system)" 1 2 "$(cat /tmp/pin)"
` + prepareRewindCopy + `
)
su-exec postgres /bin/bash -euc "$VERIFY"`
	const setup = divergentClusters + `echo "$system" >/tmp/system
echo "$pin" >/tmp/pin
echo "$before" >/tmp/before`
	const verify = `set -o pipefail
test "$(find /tmp/old /tmp/new -type f -exec sha256sum {} + | sort | sha256sum)" = "$(cat /tmp/before)"
pg_ctl -D /tmp/repaired -l /tmp/recovered.log -o "-k /tmp -p 15432 -c listen_addresses=''" -w -t 10 start >/dev/null || { cat /tmp/recovered.log; exit 1; }
test "$(psql -XAt -v ON_ERROR_STOP=1 -h /tmp -p 15432 -d postgres -c "select to_regclass('leader') is not null and to_regclass('detached') is null")" = t
pg_ctl -D /tmp/repaired -m fast -w stop >/dev/null`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	raw, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--cap-add=SETUID", "--cap-add=SETGID", "--log-driver=none", "--security-opt=no-new-privileges", "--no-healthcheck", "--user", "0", "--tmpfs", "/tmp:rw,mode=1777", "--env", "FIXTURE="+setup, "--env", "REPAIR="+repairRewind, "--env", "VERIFY="+verify, "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", fixture)
	if err != nil {
		t.Fatal(err, string(raw))
	}
	got, err := rewindOutput(raw, LeaderTerm{Timeline: 1}, RewindSnapshot{Leader: LeaderTerm{Timeline: 2}})
	if err != nil || !got.RewindNeeded {
		t.Fatal("repair output", err, string(raw))
	}
}
