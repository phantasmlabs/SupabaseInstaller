//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"testing"
	"time"
)

// Branch two disposable PG17 clusters, then compare the hash of every file
// before and after the dry run. The only writable storage is a private tmpfs.
func TestRewindDryRunLive(t *testing.T) {
	if os.Getenv("HA_REWIND_DRY_LIVE") != "1" {
		t.Skip("set HA_REWIND_DRY_LIVE=1 to use the cached PG17 image")
	}
	const fixture = divergentClusters + `set -- "$target" "$source" "$system" 1 2 "$pin"
(
` + rewindCheck + `
)
test "$(manifest)" = "$before"
`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	raw, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--log-driver=none", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "--user", "postgres", "--cap-drop=ALL", "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", fixture)
	if err != nil {
		t.Fatal("divergence fixture", err)
	}
	result, err := rewindOutput(raw, LeaderTerm{Timeline: 1}, RewindSnapshot{Leader: LeaderTerm{Timeline: 2}})
	if err != nil || !result.RewindNeeded {
		t.Fatal("dry run did not detect divergence", err, string(raw))
	}
	t.Log("divergence", result.DivergenceLSN, "checkpoint", result.CheckpointLSN, "file hashes unchanged")
}

const divergentClusters = `set -euo pipefail
export LC_ALL=C
target=/tmp/old
source=/tmp/new
initdb -D "$target" --auth=trust --no-locale --data-checksums -U postgres >/dev/null
cp -a "$target" "$source"
start() {
 pg_ctl -D "$1" -l /tmp/log -o "-k /tmp -p 15432 -c listen_addresses=''" -w -t 10 start >/dev/null || { cat /tmp/log; exit 1; }
}
stop() { pg_ctl -D "$1" -m fast -w stop >/dev/null; }
touch "$source/standby.signal"
start "$source"
pg_ctl -D "$source" promote -w -t 10 >/dev/null
psql -X -v ON_ERROR_STOP=1 -h /tmp -p 15432 -d postgres -c 'create table leader(i int)' >/dev/null
stop "$source"
start "$target"
psql -X -v ON_ERROR_STOP=1 -h /tmp -p 15432 -d postgres -c 'create table detached(i int)' >/dev/null
stop "$target"

system=$(pg_controldata "$target" | awk -F ': *' '/^Database system identifier:/ {print $2}')
pin=$(sha256sum "$source/global/pg_control" | cut -d ' ' -f1)
manifest() { find "$target" "$source" -type f -exec sha256sum {} + | sort | sha256sum; }
before=$(manifest)
`
