//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestRewindRejoinLive(t *testing.T) {
	if os.Getenv("HA_REWIND_REJOIN_LIVE") != "1" {
		t.Skip("set HA_REWIND_REJOIN_LIVE=1 for cached PG17")
	}
	const fixture = divergentClusters + `
mkdir -m 700 /tmp/repair /tmp/follower
/bin/bash -euc "$REPAIR" repair /tmp/old /tmp/new "$system" 1 2 "$pin" /tmp/repair >/dev/null
/bin/bash -euc "$STAGE" stage /tmp/repair "$system" 2 /tmp/follower >/dev/null
hash_inputs(){ find /tmp/repair /tmp/follower -type f -exec sha256sum {} + | sort | sha256sum; }
orig=$(hash_inputs)
/bin/bash -euc "$TRIAL" rejoin /tmp/new /tmp/repair /tmp/follower "$system" 2 "$pin" "$STAGE" || { cat /tmp/trial.log; exit 1; }
test "$(manifest)" = "$before"
test "$(hash_inputs)" = "$orig"
`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	raw, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--log-driver=none", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "--user", "postgres", "--cap-drop=ALL", "--env", "REPAIR="+repairRewind, "--env", "STAGE="+stageRewindFollower, "--env", "TRIAL="+rejoinTrialScript, "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", fixture)
	if err != nil {
		t.Fatal(err, string(raw))
	}
	if _, err := parseRejoinTrial(raw, RewindFollower{}); err != nil {
		t.Fatal(err, string(raw))
	}
	t.Log(string(raw))
}
