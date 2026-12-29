//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// Exercise only the control-data reader in a disposable tmpfs. No deployment
// volumes or Agent files are accessible from this networkless container.
func TestRewindProbeLive(t *testing.T) {
	if os.Getenv("HA_REWIND_PROBE_LIVE") != "1" {
		t.Skip("set HA_REWIND_PROBE_LIVE=1 to use the cached PG17 image")
	}
	const fixture = `
data=/tmp/testdata
config=/tmp/testconfig
mkdir "$config"
initdb --no-locale --data-checksums -D "$data" >/dev/null
system=$(LC_ALL=C pg_controldata "$data" | awk -F ': *' '/^Database system identifier:/ {print $2}')
key=$config/pgsodium_root.key
printf '%064d' 1 >"$key"
echo "proof $system $(sha256sum "$key")" >"$config/.ha-seed"
set -- "$data" "$config" .ha-seed proof "$system"
if test "$MODE" = blocked; then touch "$data/standby.signal"; fi
`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, mode := range []string{"stopped", "blocked"} {
		raw, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--log-driver=none", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "--user", "postgres", "--env", "MODE="+mode, "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", fixture+rewindProbe)
		if mode == "blocked" {
			if err == nil || len(raw) > 0 {
				t.Fatal("standby signal accepted")
			}
		} else if err != nil || !strings.Contains(string(raw), "Data page checksum version:") {
			t.Fatal("offline control probe failed", err)
		}
	}
}
