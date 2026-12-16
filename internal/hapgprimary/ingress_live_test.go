//go:build integration

package hapgprimary

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Run the actual gate and SQL clients in one disposable network namespace.
// The fixture uses a local image and a tmpfs database, with no published
// ports, Docker socket, real project credentials, or host mounts.
func TestWriterIngressDocker(t *testing.T) {
	if os.Getenv("HA_WRITER_GATE_LIVE") != "1" {
		t.Skip("HA_WRITER_GATE_LIVE=1 requires local Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "writer.test")
	build := exec.CommandContext(ctx, "go", "test", "-tags=integration", "-c", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	f, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none", "--tmpfs", "/tmp:exec,mode=1777", "--user", "postgres", "-i", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
 cat >/tmp/writer.test
 chmod 700 /tmp/writer.test
 initdb -D /tmp/db --auth=trust -U supabase_admin --no-locale >/dev/null
 pg_ctl -D /tmp/db -o "-k /tmp -p 15432" -l /tmp/postgres.log -w start
 HA_WRITER_GATE_CHILD=1 /tmp/writer.test -test.run='^TestWriterIngressPostgres$' -test.timeout=30s -test.v
 pg_ctl -D /tmp/db -m fast -w stop
`)
	cmd.Stdin = f
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestWriterIngressPostgres ") {
		t.Fatalf("isolated SQL: %v %s", err, out)
	}
	t.Log(string(out))
}

func TestWriterIngressPostgres(t *testing.T) {
	if os.Getenv("HA_WRITER_GATE_CHILD") != "1" {
		t.Skip("isolated PostgreSQL child")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	term := gateTerm()
	confirmed := true
	g := &WriterGate{previous: term, localSeat: term.Seat, expires: time.Now().Add(time.Minute), observe: func(context.Context) (LeaderObservation, error) {
		if !confirmed {
			return LeaderObservation{}, ErrLeadershipUnknown
		}
		return LeaderObservation{term: term, started: time.Now()}, nil
	}}
	l := writerListener(t)
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	target := WriterTarget{Scope: term.Scope, SystemID: term.SystemID, Seat: term.Seat, Address: netip.MustParseAddrPort("127.0.0.1:15432")}
	done := make(chan error, 1)
	go func() { done <- g.ServeWriter(ctx, l, target, 4) }()
	psql := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, "psql", "-X", "-qAtw", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", port, "-U", "supabase_admin", "-d", "postgres")
		cmd.Env = append(os.Environ(), "PGCONNECT_TIMEOUT=2")
		return cmd
	}
	query := func(statement string) (string, error) {
		cmd := psql()
		cmd.Stdin = strings.NewReader(statement)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	if _, err := query("SELECT 1;"); err == nil {
		t.Fatal("admitted without authority")
	}
	g.refresh(ctx)
	if result, err := query("CREATE TABLE marker(n int); INSERT INTO marker VALUES(1) RETURNING n;"); err != nil || result != "1" {
		t.Fatal("write", result, err)
	}
	client := psql()
	in, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := client.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(in, "BEGIN; INSERT INTO marker VALUES(2) RETURNING n;\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewScanner(out)
	if !reader.Scan() || reader.Text() != "2" {
		t.Fatal("missing uncommitted marker")
	}
	confirmed = false
	g.refresh(ctx)
	if _, err := io.WriteString(in, "COMMIT;\n"); err != nil {
		t.Fatal(err)
	}
	in.Close()
	if err := client.Wait(); err == nil || ctx.Err() != nil {
		t.Fatal("old session not revoked", err)
	}
	if _, err := query("INSERT INTO marker VALUES(3);"); err == nil {
		t.Fatal("write during lost authority")
	}
	confirmed = true
	g.refresh(ctx)
	if result, err := query("SELECT array_agg(n ORDER BY n) FROM marker;"); err != nil || result != "{1}" {
		t.Fatal("unexpected write after revoke", result, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
