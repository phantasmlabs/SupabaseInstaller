//go:build integration

package hapooler

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Only cached images. Both processes share an isolated loopback interface;
// there are no published ports, external networks, host mounts or real tenants.
func TestIsolatedTenant(t *testing.T) {
	if os.Getenv("HA_POOLER_LAB") != "1" {
		t.Skip("set HA_POOLER_LAB=1 for local Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	docker := func(input string, args ...string) string {
		c := exec.CommandContext(ctx, "docker", args...)
		c.Stdin = strings.NewReader(input)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated tenant fixture: %s: %s", err, strings.ReplaceAll(string(out), "lab-only-password", "[filtered]"))
		}
		return strings.TrimSpace(string(out))
	}
	id := docker("", "run", "--pull=never", "--rm", "-d", "--network=none", "--tmpfs", "/tmp:mode=1777", "--user", "postgres", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
 initdb -D /tmp/lab --auth=trust -U supabase_admin --no-locale
 pg_ctl -D /tmp/lab -o "-p 15432 -k /tmp" -w start
 createdb -p 15432 -h /tmp -U supabase_admin _supabase
 touch /tmp/ready
 sleep 270
 `)
	if len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
		t.Fatal("unexpected fixture id")
	}
	defer func() {
		if err := exec.Command("docker", "rm", "-f", "-v", id).Run(); err != nil {
			t.Errorf("cleanup database fixture: %v", err)
		}
	}()
	docker("", "exec", id, "sh", "-ec", "for i in $(seq 1 60); do test ! -f /tmp/ready || exit 0; sleep .2; done; exit 1")
	const poolEnv = `export NODE_IP=127.0.0.1 POSTGRES_HOST=127.0.0.1 POSTGRES_PORT=15432 POSTGRES_DB=postgres POSTGRES_PASSWORD=lab-only-password
export DATABASE_URL=ecto://supabase_admin:lab-only-password@127.0.0.1:15432/_supabase
export SECRET_KEY_BASE=$(printf '%080d' 1) VAULT_ENC_KEY=$(printf '%032d' 2) API_JWT_SECRET=$(printf '%040d' 3) METRICS_JWT_SECRET=$(printf '%040d' 4)
export POOLER_TENANT_ID=lab POOLER_MAX_CLIENT_CONN=40 POOLER_DEFAULT_POOL_SIZE=4 POOLER_POOL_MODE=transaction DB_POOL_SIZE=3 REGION=local PORT=4000 CLUSTER_POSTGRES=true
export ERL_AFLAGS="-proto_dist inet_tcp +S 2:2 +SDcpu 1 +SDio 1"
`
	run := func(body string) {
		out := docker(poolEnv+`bootstrap() { /app/bin/supavisor eval "$(cat <<'END_SCRIPT'
`+string(Script())+`
END_SCRIPT
)"; }
verify() { /app/bin/supavisor eval "$(cat <<'END_SCRIPT'
`+string(VerifyScript())+`
END_SCRIPT
)"; }
move() { /app/bin/supavisor eval "$(cat <<'END_SCRIPT'
`+string(MoveScript())+`
END_SCRIPT
)"; }
`+body, "run", "--pull=never", "--rm", "-i", "--network=container:"+id, "--entrypoint", "/bin/sh", "supabase/supavisor:2.9.5", "-es")
		if strings.Contains(out, "lab-only-password") {
			t.Fatal("credential in output")
		}
	}
	run("/app/bin/migrate && bootstrap && bootstrap")
	uuid := docker("", "exec", id, "psql", "-p", "15432", "-h", "/tmp", "-U", "supabase_admin", "-d", "_supabase", "-Atc", "SELECT id FROM _supavisor.tenants WHERE external_id='lab'")
	if len(uuid) != 36 || strings.Trim(uuid, "0123456789abcdef-") != "" {
		t.Fatal("unexpected tenant")
	}
	query := func(sql string) string {
		return docker("", "exec", id, "psql", "-p", "15432", "-h", "/tmp", "-U", "supabase_admin", "-d", "_supabase", "-Atc", sql)
	}
	const version = "SELECT xmin::text FROM _supavisor.tenants WHERE external_id='lab'"
	before := query(version)
	verifyEnv := "export HA_EXPECT_TENANT_ID=" + uuid + "\n"
	query("ALTER DATABASE _supabase SET default_transaction_read_only = on")
	run(verifyEnv + "if verify; then exit 19; fi")
	docker("", "exec", id, "psql", "-p", "15432", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres", "-Atc", "ALTER DATABASE _supabase RESET default_transaction_read_only")
	run(verifyEnv + `
 verify
 if (export HA_EXPECT_TENANT_ID=00000000-0000-0000-0000-000000000000; verify); then exit 16; fi
 if (export POSTGRES_DB=other; verify); then exit 17; fi
 export POSTGRES_HOST=localhost DATABASE_URL=ecto://supabase_admin:lab-only-password@localhost:15432/_supabase HA_PREVIOUS_HOST=127.0.0.1 HA_PREVIOUS_PORT=15432
 if verify; then exit 18; fi
 `)
	if got := query(version); before == "" || got != before {
		t.Fatal("verification changed tenant row")
	}
	run(verifyEnv + `
 export POSTGRES_HOST=localhost DATABASE_URL=ecto://supabase_admin:lab-only-password@localhost:15432/_supabase HA_PREVIOUS_HOST=127.0.0.1 HA_PREVIOUS_PORT=15432
 if bootstrap; then exit 11; fi
 if move; then exit 12; fi
 export HA_POOL_DRAINED=yes HA_PREVIOUS_PORT=5433
 if move; then exit 13; fi
 export HA_PREVIOUS_PORT=15432
 if (export HA_EXPECT_TENANT_ID=00000000-0000-0000-0000-000000000000; move); then exit 14; fi
 if (export POSTGRES_HOST=wrong; move); then exit 15; fi
 move
 move
 verify
 bootstrap
 export POSTGRES_HOST=127.0.0.1 DATABASE_URL=ecto://supabase_admin:lab-only-password@127.0.0.1:15432/_supabase HA_PREVIOUS_HOST=localhost
 move
 verify
 bootstrap
 `)
	if os.Getenv("HA_POOLER_TCP_LAB") == "1" {
		liveTCP(t, ctx, id, uuid, poolEnv, docker, run)
		return
	}

	// Exercise the orchestrator against real Supavisor maintenance workers.
	// The traffic controller is simulated: this lab has no public listeners.
	plan := plannedMove()
	plan.TenantID = uuid
	harness := &poolHarness{t: t, plan: plan, fail: 6}
	harness.eval = func(e Endpoint, script []byte, env map[string]string) {
		// Only controlled lab values and validated UUIDs enter the shell.
		var body strings.Builder
		for key, v := range env {
			body.WriteString("export " + key + "=" + v + "\n")
		}
		body.WriteString("export DATABASE_URL=ecto://supabase_admin:lab-only-password@" + e.Host + ":" + strconv.Itoa(e.Port) + "/_supabase\n")
		body.WriteString("/app/bin/supavisor eval \"$(cat <<'HA_EVAL'\n" + string(script) + "\nHA_EVAL\n)\"")
		run(body.String())
	}
	if err := plan.Run(ctx, harness); err != ErrMove || !harness.closed || !harness.stopped {
		t.Fatal("lost move acknowledgement", err)
	}
	if err := plan.Resume(ctx, harness); err != nil || harness.closed {
		t.Fatal("resume", err)
	}
	plan.From, plan.To = plan.To, plan.From
	harness.plan = plan
	if err := plan.Run(ctx, harness); err != nil || harness.closed {
		t.Fatal("reverse move", err)
	}
	if got := docker("", "exec", id, "psql", "-p", "15432", "-h", "/tmp", "-U", "supabase_admin", "-d", "_supabase", "-Atc", "SELECT id,db_host,db_port FROM _supavisor.tenants WHERE external_id='lab'"); got != uuid+"|127.0.0.1|15432" {
		t.Fatal("rollback changed tenant identity or address")
	}
}
