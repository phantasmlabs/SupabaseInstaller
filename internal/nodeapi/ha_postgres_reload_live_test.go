//go:build integration

package nodeapi

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"supabase-manager/internal/hatruststore"
	"testing"
	"time"
)

func TestAgentPostgresReloadDocker(t *testing.T) {
	if os.Getenv("HA_AGENT_PG_RELOAD_LIVE") != "1" {
		t.Skip("requires cached PG17")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	bin := filepath.Join(t.TempDir(), "node.test")
	build := exec.CommandContext(ctx, "go", "test", "-tags=integration", "-c", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	f, err := os.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none", "--read-only", "--tmpfs", "/tmp:exec,mode=1777", "--user", "postgres", "-i", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
 cat >/tmp/node.test
 chmod 700 /tmp/node.test
 mkdir -m 700 /tmp/pg
 initdb -D /tmp/pg/data --auth=trust --no-locale >/dev/null
 HA_AGENT_PG_RELOAD_CHILD=1 /tmp/node.test -test.run='^TestAgentPostgresReloadChild$' -test.timeout=60s -test.v
 `)
	cmd.Stdin = f
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
func TestAgentPostgresReloadChild(t *testing.T) {
	if os.Getenv("HA_AGENT_PG_RELOAD_CHILD") != "1" {
		t.Skip("isolated container")
	}
	const dir = "/tmp/pg"
	t.Setenv("NODE_HA_PG_RELOAD_DIR", dir)
	q, call := reloadFixture(t, dir)
	opts := "-k /tmp -p 15432 -c ssl=on -c ssl_key_file=/tmp/pg/tls/pg-server.key -c ssl_cert_file=/tmp/pg/tls/pg-server.crt"
	start := exec.CommandContext(t.Context(), "pg_ctl", "-D", dir+"/data", "-o", opts, "-l", "/tmp/pg.log", "-w", "start")
	if out, err := start.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	defer exec.Command("pg_ctl", "-D", dir+"/data", "-m", "fast", "-w", "stop").Run()
	for _, to := range []string{"current-dual", "next-dual", "next", "next-dual", "current-dual", "current"} {
		q.To = hatruststore.ReloadPhase(to)
		call(q, 409)
		pinReload(t, dir, q)
		call(q, 204)
		call(q, 204)
		q.From = q.To
	}
}
