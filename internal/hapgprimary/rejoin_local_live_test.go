//go:build integration

package hapgprimary

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapgseed"
	"supabase-manager/internal/hapki"
)

func TestLocalRejoinDocker(t *testing.T) {
	if os.Getenv("HA_LOCAL_REJOIN_LIVE") != "1" {
		t.Skip("requires cached PG17")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	var id [16]byte
	rand.Read(id[:])
	scope := fmt.Sprintf("sbi-ha-%x", id)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keys, err := hapki.IssuePostgres(scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range keys[1] {
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	launch := func(args ...string) string {
		out, err := docker(ctx, nil, args...)
		if err != nil {
			t.Fatal(args[0], err)
		}
		return strings.TrimSpace(string(out))
	}
	image := launch("image", "inspect", "--format", "{{.Id}}", "public.ecr.aws/supabase/postgres:17.6.1.156")
	net := launch("network", "create", "--internal", scope)
	defer docker(context.Background(), nil, "network", "rm", net)
	src := member{scope: scope, alias: "pg-b", network: net, label: "fixture", image: image, mounts: []mount{{"bind", filepath.Join(dir, "pg-ca.crt"), "/source/pg-ca.crt", true}}}
	transfer := os.Getenv("HA_REJOIN_TRANSFER_IMAGE")
	pg := launch("run", "-d", "--network", scope, "--network-alias", "pg-b", "--user", "root", "--tmpfs", "/tmp:mode=1777", "--mount", "type=bind,src="+dir+",dst=/cert,readonly", "--entrypoint", "/bin/bash", image, "-euc", `
cp /cert/pg-server.* /tmp/
chown postgres:postgres /tmp/pg-server.*
chmod 0600 /tmp/pg-server.*
su-exec postgres initdb -U supabase_admin -D /tmp/src --auth=trust --no-locale
printf "local all all trust\nhostssl replication ha_repl all scram-sha-256\nhost all all all reject\n" >/tmp/src/pg_hba.conf
if test "$1" = yes; then su-exec postgres touch /tmp/src/standby.signal; fi
su-exec postgres pg_ctl -D /tmp/src -o "-k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/pg-server.crt -c ssl_key_file=/tmp/pg-server.key" -l /tmp/log -w start
if test "$1" = yes; then su-exec postgres pg_ctl -D /tmp/src -w promote; fi
touch /tmp/ready
sleep 200`, "source", map[bool]string{true: "yes", false: "no"}[transfer != ""])
	defer docker(context.Background(), nil, "rm", "-fv", pg)
	var key [32]byte
	rand.Read(key[:])
	password := base64.RawURLEncoding.EncodeToString(key[:])
	pass := hapgseed.ReplicationPassword(password, strings.Repeat("c", 64))
	sql := func(s string) string {
		raw, err := docker(ctx, []byte(s), "exec", "-i", pg, "/bin/bash", "-euc", `until test -f /tmp/ready && pg_isready -h /tmp -U supabase_admin -d postgres >/dev/null; do test "$SECONDS" -lt 15;sleep .1;done
exec psql -XqAt -v ON_ERROR_STOP=1 -U supabase_admin -h /tmp -d postgres`)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	system := sql("CREATE ROLE ha_repl REPLICATION LOGIN PASSWORD '" + pass + "';SELECT system_identifier FROM pg_control_system();")
	term := LeaderTerm{Scope: scope, Seat: "B", SystemID: system, Timeline: 1, Lease: 11, Revision: 21, Cluster: 55}
	if transfer != "" {
		if sql("CHECKPOINT; SELECT timeline_id FROM pg_control_checkpoint();") != "2" {
			t.Fatal("promotion failed")
		}
		term.Timeline = 2
	}
	guard := func() bool { return true }
	clone, err := cloneLocal(ctx, src, "A", term, 100, []byte(pass), guard)
	if clone.Standby.Volume != "" {
		defer docker(context.Background(), nil, "volume", "rm", clone.Standby.Volume)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if clone.ContainerID == "" {
			return
		}
		if err := clone.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	old := clone.Replay
	sql("create table rejoin_marker(v bigint);insert into rejoin_marker values(47);")
	if err := clone.Verify(ctx, guard); err != nil || clone.Replay <= old {
		t.Fatal("WAL replay", err)
	}
	if got := sql("SELECT count(*) FROM pg_stat_replication r JOIN pg_stat_ssl s USING(pid) WHERE s.ssl AND r.usename='ha_repl' AND r.state='streaming'"); got != "1" {
		t.Fatal("no TLS stream", got)
	}
	if err := clone.Verify(ctx, func() bool { return false }); err == nil || clone.Streaming {
		t.Fatal("lost fence")
	}

	if err := clone.Verify(ctx, guard); err != nil {
		t.Fatal(err)
	}
	proof := HandoffEvidence{Current: term, Previous: LeaderTerm{Seat: "A"}, ReplayLSN: 1}
	if err := clone.detachShadow(ctx, proof, func(context.Context, HandoffEvidence) error { return nil }, func(_ context.Context, fn func() error) error { return fn() }, clone.Stop); err != nil || clone.ContainerID != "" || clone.Streaming {
		t.Fatal("detach", err)
	}
	if transfer != "" {
		testTargetTransfer(t, ctx, transfer, dir, clone, password, sql)
	}
	// Exercise only the offline transition, never start Patroni on this fixture.
	raw, err := docker(ctx, []byte(strings.Repeat("1", 64)+"{}"), "run", "-i", "--rm", "--pull=never", "--network=none", "--tmpfs", "/run/supabase-ha:mode=0700", "--mount", "type=volume,src="+clone.Standby.Volume+",dst=/var/lib/postgresql/data,volume-nocopy", "--entrypoint", "/bin/bash", image, "-euc", seatLoad+"\n"+seatStart+`
test "$(cat /run/supabase-ha/patroni.json)" = '{}'
test "$(wc -c </etc/postgresql-custom/pgsodium_root.key)" -eq 64
test -f "$PGDATA/standby.signal"
test ! -s "$PGDATA/postgresql.conf"
echo ok`)
	if err != nil || string(raw) != "ok\n" {
		t.Fatalf("offline member handoff failed: %v %q", err, raw)
	}
}
