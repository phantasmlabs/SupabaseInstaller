//go:build integration

package hapgprimary

import (
	"context"
	"os"
	"testing"
	"time"
)

// Exercise real promotion and rewind against the independent snapshot. Both
// databases and the copy disappear with the test container's private tmpfs.
func TestRewindCaptureLive(t *testing.T) {
	if os.Getenv("HA_REWIND_CAPTURE_LIVE") != "1" {
		t.Skip("set HA_REWIND_CAPTURE_LIVE=1 for cached PG17")
	}
	const fixture = `set -eo pipefail
export LC_ALL=C
su-exec postgres /bin/bash -euc '
initdb -D /tmp/old --auth=trust --no-locale --data-checksums -U postgres >/dev/null
cp -a /tmp/old /tmp/stage
touch /tmp/stage/standby.signal
for path in /tmp/stage /tmp/old; do
 pg_ctl -D "$path" -l /tmp/log -o "-k /tmp -p 15432 -c listen_addresses=" -w -t 10 start >/dev/null
 if test "$path" = /tmp/stage; then pg_ctl -D "$path" promote -w -t 10 >/dev/null; fi
 psql -X -v ON_ERROR_STOP=1 -h /tmp -p 15432 -d postgres -c "create table branch(i int)" >/dev/null
 pg_ctl -D "$path" -m fast -w stop >/dev/null
done
'
system=$(su-exec postgres pg_controldata /tmp/stage | awk -F ': *' '/^Database system identifier:/ {print $2}')
pin=$(su-exec postgres sha256sum /tmp/stage/global/pg_control | cut -d ' ' -f1)
mkdir /tmp/snapshot
set -- /tmp/stage /tmp/snapshot "$system" 2 "$pin"
(
` + captureRewind + `
) >/dev/null
su-exec postgres touch /tmp/stage/standby.signal
su-exec postgres test ! -e /tmp/snapshot/standby.signal
mkdir /tmp/rejected
if /bin/bash -euc "$CAPTURE" capture /tmp/stage /tmp/rejected "$system" 2 "$pin"; then exit 1; fi
exec su-exec postgres /bin/bash -euc "$REWIND" check /tmp/old /tmp/snapshot "$system" 1 2 "$pin"`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	raw, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--cap-add=SETUID", "--cap-add=SETGID", "--log-driver=none", "--security-opt=no-new-privileges", "--no-healthcheck", "--user", "0", "--tmpfs", "/tmp:rw,mode=1777", "--env", "CAPTURE="+captureRewind, "--env", "REWIND="+rewindCheck, "--entrypoint", "/bin/bash", "public.ecr.aws/supabase/postgres:17.6.1.156", "-euc", fixture)
	if err != nil {
		t.Fatal("snapshot fixture", err, string(raw))
	}
	report, err := rewindOutput(raw, LeaderTerm{Timeline: 1}, RewindSnapshot{Leader: LeaderTerm{Timeline: 2}})
	if err != nil || !report.RewindNeeded {
		t.Fatal("missing divergence", err, string(raw))
	}
}
