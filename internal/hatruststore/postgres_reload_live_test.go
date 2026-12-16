//go:build integration

package hatruststore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestPostgresReloadDocker(t *testing.T) {
	if os.Getenv("HA_PG_RELOAD_LIVE") != "1" {
		t.Skip("requires cached PG17 image")
	}
	runPostgresContainer(t, "TestPostgresReloadChild")
}

func runPostgresContainer(t *testing.T, child string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "reload.test")
	build := exec.CommandContext(ctx, "go", "test", "-tags=integration", "-c", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %v %s", err, out)
	}
	f, err := os.Open(binary)
	must(t, err)
	defer f.Close()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none", "--read-only", "--tmpfs", "/tmp:exec,mode=1777", "--user", "postgres", "-i", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
 cat >/tmp/reload.test
 chmod 700 /tmp/reload.test
 initdb -D /tmp/db --auth=trust --no-locale >/dev/null
 HA_PG_RELOAD_CHILD=1 /tmp/reload.test -test.run='^`+child+`$' -test.timeout=90s -test.v
`)
	cmd.Stdin = f
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("PG reload %v %s", err, out)
	}
}

func TestPostgresReloadChild(t *testing.T) {
	if os.Getenv("HA_PG_RELOAD_CHILD") != "1" {
		t.Skip("isolated container only")
	}
	root, q, pg := pgFixture(t)
	opts := "-k /tmp -p 15432 -c ssl=on -c ssl_key_file=" + pg.Dir + "/tls/pg-server.key -c ssl_cert_file=" + pg.Dir + "/tls/pg-server.crt"
	start := exec.CommandContext(t.Context(), "pg_ctl", "-D", "/tmp/db", "-o", opts, "-l", "/tmp/postgres.log", "-w", "start")
	if out, err := start.CombinedOutput(); err != nil {
		log, _ := os.ReadFile("/tmp/postgres.log")
		t.Fatalf("start %v %s %s", err, out, log)
	}
	defer exec.Command("pg_ctl", "-D", "/tmp/db", "-m", "fast", "-w", "stop").Run()
	signal := func(ctx context.Context) error {
		return exec.CommandContext(ctx, "pg_ctl", "-D", "/tmp/db", "reload").Run()
	}
	pg.Signal = signal
	move := func(from, to ReloadPhase) error { return ReloadPostgres(t.Context(), root, q, from, to, pg) }
	must(t, move(CurrentOnly, CurrentOverlap))
	calls := 0
	pg.Signal = func(ctx context.Context) error {
		calls++
		if err := signal(ctx); err != nil {
			return err
		}
		if calls == 1 {
			// Confirm that the server really switched before losing the receipt.
			must(t, checkPGProbe(ctx, pg))
			return errors.New("lost receipt")
		}
		return nil
	}
	if err := move(CurrentOverlap, NextOverlap); err != errUnavailable || calls != 2 {
		t.Fatalf("rollback %v calls=%d", err, calls)
	}
	pg.Signal = signal
	must(t, move(CurrentOverlap, NextOverlap))
	must(t, move(NextOverlap, NextOnly))
	must(t, move(NextOnly, NextOverlap))
	must(t, move(NextOverlap, CurrentOverlap))
	must(t, move(CurrentOverlap, CurrentOnly))
	pg.Signal = func(context.Context) error { return errors.New("no acknowledgement") }
	if move(CurrentOnly, CurrentOverlap) != ErrPostgresUnconfirmed {
		t.Fatal("unconfirmed rollback accepted")
	}
}

func checkPGProbe(ctx context.Context, pg PostgresRuntime) error {
	f := map[string][]byte{}
	for _, n := range []string{"pg-ca.crt", "pg-server.crt"} {
		b, err := os.ReadFile(filepath.Join(pg.Dir, "tls", n))
		if err != nil {
			return err
		}
		defer clear(b)
		f[n] = b
	}
	for !pg.probe(ctx, "pg-b", f) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}
