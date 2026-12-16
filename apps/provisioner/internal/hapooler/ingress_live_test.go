//go:build integration

package hapooler

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The Go gate and psql run in the database's private, network=none namespace.
// The host launches short-lived workers and the long-running pool in response
// to a fixed vocabulary over stdin/stdout. No Docker socket is mounted.
func liveTCP(t *testing.T, ctx context.Context, id, uuid, env string, docker func(string, ...string) string, run func(string)) {
	binary := filepath.Join(t.TempDir(), "pool.test")
	build := exec.CommandContext(ctx, "go", "test", "-tags=integration", "-c", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if raw, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build gate: %v %s", err, raw)
	}
	docker("", "cp", binary, id+":/pool.test")
	docker(`CREATE ROLE pgbouncer LOGIN PASSWORD 'lab-only-password';
 CREATE ROLE appuser LOGIN PASSWORD 'lab-only-password';
 CREATE SCHEMA pgbouncer;
 CREATE FUNCTION pgbouncer.get_auth(text) RETURNS TABLE(username text,password text) LANGUAGE SQL SECURITY DEFINER SET search_path=pg_catalog AS $$ SELECT rolname::text,rolpassword FROM pg_authid WHERE rolname=$1 AND rolname='appuser' $$;
 GRANT USAGE ON SCHEMA pgbouncer TO pgbouncer;`, "exec", "-i", id, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-p", "15432", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres")
	var pool string
	defer func() {
		if pool != "" {
			exec.Command("docker", "rm", "-fv", pool).Run()
		}
	}()
	start := func(host string) {
		if pool != "" {
			t.Fatal("already running")
		}
		pool = docker("", "run", "--pull=never", "--rm", "-d", "--network=container:"+id, "--entrypoint", "/bin/sh", "supabase/supavisor:2.9.5", "-ec", env+"export POSTGRES_HOST="+host+" DATABASE_URL=ecto://supabase_admin:lab-only-password@"+host+":15432/_supabase\nexec /app/bin/server")
		if len(pool) != 64 || strings.Trim(pool, "abcdef0123456789") != "" {
			t.Fatal("bad pool id")
		}
	}
	start("127.0.0.1")
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", "-e", "HA_POOL_CHILD="+uuid, id, "/pool.test", "-test.run=^TestIngressChild$", "-test.v")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer cmd.Process.Kill()
	scan := bufio.NewScanner(out)
	for scan.Scan() {
		line := scan.Text()
		if !strings.HasPrefix(line, "gate:") {
			t.Log(strings.ReplaceAll(line, "lab-only-password", "[filtered]"))
			continue
		}
		switch line {
		case "gate:stop":
			if pool == "" {
				t.Fatal("not running")
			}
			docker("", "stop", "-t", "5", pool)
			pool = ""
		case "gate:start":
			start("localhost")
		case "gate:verify-old":
			run("export HA_EXPECT_TENANT_ID=" + uuid + "\nverify")
		case "gate:verify-new", "gate:move":
			operation := "verify"
			if line == "gate:move" {
				if pool != "" {
					t.Fatal("move before stop")
				}
				operation = "move"
			}
			run("export HA_EXPECT_TENANT_ID=" + uuid + " HA_POOL_DRAINED=yes HA_PREVIOUS_HOST=127.0.0.1 HA_PREVIOUS_PORT=15432 POSTGRES_HOST=localhost DATABASE_URL=ecto://supabase_admin:lab-only-password@localhost:15432/_supabase\n" + operation)
		default:
			t.Fatal("unexpected control request")
		}
		fmt.Fprintln(in, "ok")
	}
	if err = cmd.Wait(); err != nil || scan.Err() != nil {
		t.Fatal("gate fixture failed", err)
	}
}

type localPool struct {
	input   *bufio.Scanner
	target  Endpoint
	stopped bool
}

func (p *localPool) call(op string) error {
	fmt.Println("gate:" + op)
	if !p.input.Scan() || p.input.Text() != "ok" {
		return ErrIngress
	}
	return nil
}

// The isolated test namespace has exactly one owner for its entire lifetime.
func (p *localPool) WithLease(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

func (p *localPool) Stop(context.Context) error {
	if err := p.call("stop"); err != nil {
		return err
	}
	p.stopped = true
	return nil
}
func (p *localPool) Start(ctx context.Context, e Endpoint) error {
	if err := p.call("start"); err != nil {
		return err
	}
	p.stopped, p.target = false, e
	return p.wait(ctx)
}
func (p *localPool) Eval(_ context.Context, e Endpoint, script []byte, env map[string]string) error {
	if bytes.Equal(script, MoveScript()) && env["HA_POOL_DRAINED"] == "yes" && p.stopped {
		return p.call("move")
	}
	if !bytes.Equal(script, VerifyScript()) {
		return ErrIngress
	}
	if e.Host == "localhost" {
		return p.call("verify-new")
	}
	return p.call("verify-old")
}
func psql(ctx context.Context, port int) *exec.Cmd {
	c := exec.CommandContext(ctx, "psql", "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-U", "appuser.lab", "-d", "postgres")
	c.Env = append(os.Environ(), "PGPASSWORD=lab-only-password", "PGSSLMODE=disable", "PGCONNECT_TIMEOUT=2")
	return c
}
func sqlReady(ctx context.Context, port int) bool {
	c := psql(ctx, port)
	c.Stdin = strings.NewReader("select current_user,inet_server_port();\n")
	out, err := c.Output()
	return err == nil && strings.TrimSpace(string(out)) == "appuser|15432"
}
func (p *localPool) wait(ctx context.Context) error {
	for i := 0; i < 60 && ctx.Err() == nil; i++ {
		if sqlReady(ctx, 5432) && sqlReady(ctx, 6543) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("session or transaction SQL unavailable")
}
func (p *localPool) Observe(ctx context.Context) ([]Observation, error) {
	rows := []Observation{{Name: "pool", Target: p.target, Stopped: p.stopped, Ready: !p.stopped}}
	for _, port := range []int{5432, 6543} {
		if p.stopped {
			conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
			if err == nil {
				conn.Close()
				return nil, ErrStopped
			}
			if !errors.Is(err, syscall.ECONNREFUSED) {
				return nil, ErrStopped
			}
		} else if !sqlReady(ctx, port) {
			return nil, ErrReady
		}
	}
	return rows, nil
}

func TestIngressChild(t *testing.T) {
	uuid := os.Getenv("HA_POOL_CHILD")
	if !tenantPattern.MatchString(uuid) || os.Args[0] != "/pool.test" {
		t.Skip("internal isolated fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	m := plannedMove()
	m.TenantID, m.Replicas = uuid, []string{"pool"}
	pool := &localPool{input: bufio.NewScanner(os.Stdin), target: m.From}
	if err := pool.wait(ctx); err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddrPort("127.0.0.1:0")
	g, err := NewTCPIngress(uuid, []TCPRoute{{"session", "pool", addr, Endpoint{"127.0.0.1", 5432}}, {"transaction", "pool", addr, Endpoint{"127.0.0.1", 6543}}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if g.Activate() != nil {
		t.Fatal("cannot open")
	}
	var ports []int
	var sessions []*exec.Cmd
	var inputs []io.WriteCloser
	for _, name := range []string{"session", "transaction"} {
		target, _ := g.Address(name)
		port := int(target.Port())
		c := psql(ctx, port)
		stdin, _ := c.StdinPipe()
		stdout, _ := c.StdoutPipe()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(stdin, "select 42;")
		if line, _ := bufio.NewReader(stdout).ReadString('\n'); line != "42\n" {
			t.Fatal("no session")
		}
		sessions = append(sessions, c)
		ports = append(ports, port)
		inputs = append(inputs, stdin)
	}
	result := make(chan error, 1)
	go func() { result <- g.Run(ctx, m, pool) }()
	for {
		select {
		case err := <-result:
			t.Fatal("premature completion", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
		open, counts, err := g.Status()
		if err != nil || counts["pool"] != 2 {
			t.Fatal("lost client count")
		}
		if !open {
			break
		}
	}
	for _, port := range ports {
		if sqlReady(ctx, port) {
			t.Fatal("client admitted while draining")
		}
	}
	for i, in := range inputs {
		fmt.Fprintln(in, "select 1;")
		in.Close()
		if err := sessions[i].Wait(); err != nil {
			t.Fatal("interrupted active client", err)
		}
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	for _, port := range ports {
		if !sqlReady(ctx, port) {
			t.Fatal("SQL unavailable after restoring traffic")
		}
	}
	t.Log("two existing clients drained, new clients rejected, both SQL routes restored")
}
