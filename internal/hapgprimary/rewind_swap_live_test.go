//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRewindSwapLive(t *testing.T) {
	if os.Getenv("HA_REWIND_SWAP_LIVE") != "1" {
		t.Skip("set HA_REWIND_SWAP_LIVE=1 for cached PG17")
	}
	const fixture = divergentClusters + `
mkdir -m 700 /tmp/repair /tmp/follower /tmp/swap /tmp/revert
/bin/bash -euc "$REPAIR" repair /tmp/old /tmp/new "$system" 1 2 "$pin" /tmp/repair >/dev/null
/bin/bash -euc "$STAGE" stage /tmp/repair "$system" 2 /tmp/follower >/dev/null
hash_inputs(){ find /tmp/repair /tmp/follower -type f -exec sha256sum {} + | sort | sha256sum; }
orig=$(hash_inputs)
attempt(){ /bin/bash -euc "$1" trial /tmp/new /tmp/repair /tmp/follower "$system" 2 "$pin" "$STAGE" /tmp/old 1 "$2"; }
# Force the first post-swap startup to fail. The old offline copy must
# remain byte-identical even when the candidate cannot be launched.
test "$(attempt "$INJECT" /tmp/revert 2>/tmp/failure)" = rolled-back
test ! -e /tmp/leader/postmaster.pid
test ! -e /tmp/revert/follower/postmaster.pid
test "$(readlink /tmp/revert/pgdata)" = former
diff -qr /tmp/old /tmp/revert/pgdata
rmdir /tmp/rewind-upstream /tmp/rewind-follower
mv /tmp/leader /tmp/unused
attempt "$SWAP" /tmp/swap || { cat /tmp/trial.log; exit 1; }
test "$(readlink /tmp/swap/pgdata)" = follower
test -f /tmp/swap/pgdata/standby.signal
test ! -e /tmp/swap/pgdata/postmaster.pid
diff -qr /tmp/old /tmp/swap/former
test "$(manifest)" = "$before"
test "$(hash_inputs)" = "$orig"
`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	inject := strings.Replace(rewindSwapScript, `start "$rejoin"`, `echo 'invalid_setting = 1' >>"$rejoin/postgresql.conf"
 start "$rejoin"`, 1)
	raw, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--log-driver=none", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "--user", "postgres", "--cap-drop=ALL", "--env", "REPAIR="+repairRewind, "--env", "STAGE="+stageRewindFollower, "--env", "SWAP="+rewindSwapScript, "--env", "INJECT="+inject, "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", fixture)
	if err != nil {
		t.Fatal(err, string(raw))
	}
	if _, err := parseRejoinTrial(raw, RewindFollower{}); err != nil {
		t.Fatal(err, string(raw))
	}
	t.Log(string(raw))
}
