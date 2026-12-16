//go:build integration

package hatruststore

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPatroniReloadDocker(t *testing.T) {
	cache := os.Getenv("HA_PATRONI_RELOAD_CACHE")
	if cache == "" {
		t.Skip("requires verified arm64 HA lab cache")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "patroni.test")
	build := exec.CommandContext(ctx, "go", "test", "-tags=integration", "-c", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	pack := exec.CommandContext(ctx, "python3", "-B", "-c", `
import sys
from pathlib import Path
sys.path.insert(0,"../../scripts/ha-lab")
from fixture import dependencies, inputs, archive
pg,etcd=inputs(dependencies(Path(sys.argv[1])))
pg.update(etcd)
pg["tmp/patroni.test"]=Path(sys.argv[2]).read_bytes()
sys.stdout.buffer.write(archive(pg))`, cache, binary)
	archive, err := pack.Output()
	must(t, err)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none", "--tmpfs", "/tmp:exec,mode=1777", "-i", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
cd /
tar xf -
apk add --quiet --no-network --no-scripts /tmp/ha/*.apk
chmod 755 /tmp/patroni.test
export PYTHONPATH=/opt/lab PYTHONDONTWRITEBYTECODE=1 HA_PATRONI_CHILD=1
cd /tmp
exec su-exec postgres ./patroni.test -test.run='^TestPatroniReloadChild$' -test.timeout=90s -test.v`)
	cmd.Stdin = bytes.NewReader(archive)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
}

func TestPatroniReloadChild(t *testing.T) {
	if os.Getenv("HA_PATRONI_CHILD") != "1" {
		t.Skip("isolated container only")
	}
	root, q, pg := pgFixture(t)
	ctx := t.Context()
	dir := pg.Dir
	log, err := os.Create(dir + "/log")
	must(t, err)
	defer log.Close()
	defer func() {
		if t.Failed() {
			b, _ := os.ReadFile(log.Name())
			t.Log(string(b[max(0, len(b)-2600):]))
		}
	}()
	start := func(bin string, args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, bin, args...)
		c.Stdout, c.Stderr = log, log
		must(t, c.Start())
		t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
		return c
	}
	start("etcd", "--data-dir="+dir+"/dcs", "--listen-client-urls=http://127.0.0.1:2379", "--advertise-client-urls=http://127.0.0.1:2379")
	cfg := map[string]any{
		"scope": q.Current.Scope, "name": "pg-b",
		"etcd3":      map[string]any{"host": "127.0.0.1:2379"},
		"bootstrap":  map[string]any{"dcs": map[string]any{"ttl": 20, "loop_wait": 1, "retry_timeout": 3}, "initdb": []string{"data-checksums"}},
		"restapi":    map[string]any{"listen": "127.0.0.1:8008", "connect_address": "127.0.0.1:8008", "certfile": dir + "/tls/pg-server.crt", "keyfile": dir + "/tls/pg-server.key"},
		"postgresql": map[string]any{"data_dir": dir + "/data", "listen": "127.0.0.1:15432", "connect_address": "127.0.0.1:15432", "use_unix_socket": true, "authentication": map[string]any{"superuser": map[string]string{"username": "postgres", "password": "local"}, "replication": map[string]string{"username": "replica", "password": "local"}}, "parameters": map[string]any{"ssl": "on", "ssl_cert_file": dir + "/tls/pg-server.crt", "ssl_key_file": dir + "/tls/pg-server.key", "unix_socket_directories": dir}},
	}
	raw, err := json.Marshal(cfg)
	must(t, err)
	must(t, os.WriteFile(dir+"/config.json", raw, 0600))
	proc := start("python3", "-m", "patroni", dir+"/config.json")
	pg.Signal = func(c context.Context) error {
		return exec.CommandContext(c, "pg_ctl", "-D", dir+"/data", "reload").Run()
	}
	p := PatroniRuntime{Endpoint: netip.MustParseAddrPort("127.0.0.1:8008"), Role: "primary", Signal: func(context.Context) error { return proc.Process.Signal(syscall.SIGHUP) }}
	s := PostgresSeat{Root: root, Pair: q, Runtime: pg}
	for until := time.Now().Add(25 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		out, err := exec.CommandContext(ctx, "psql", "-XAt", "-h", dir, "-p", "15432", "-d", "postgres", "-c", "SELECT system_identifier FROM pg_control_system()").Output()
		if err == nil {
			p.SystemID = strings.TrimSpace(string(out))
			if p.ReloadPatroni(ctx, s, CurrentOnly, CurrentOverlap) == nil {
				break
			}
		}
		if time.Now().After(until) {
			t.Fatal("initial overlap not confirmed", p.SystemID)
		}
	}
	bad := p
	bad.SystemID = "1"
	if bad.ReloadPatroni(ctx, s, CurrentOverlap, NextOverlap) == nil {
		t.Fatal("accepted wrong cluster")
	}
	injected := p
	signals := 0
	injected.Signal = func(c context.Context) error {
		signals++
		if signals == 1 {
			return errUnavailable
		}
		return p.Signal(c)
	}
	if err := injected.ReloadPatroni(ctx, s, CurrentOverlap, NextOverlap); err != errUnavailable || signals != 2 || !s.matches(ctx, CurrentOverlap) {
		t.Fatalf("rollback: %v signals=%d", err, signals)
	}
	for _, pair := range [][2]ReloadPhase{{CurrentOnly, CurrentOverlap}, {CurrentOverlap, NextOverlap}, {NextOverlap, NextOnly}, {NextOnly, NextOverlap}, {NextOverlap, CurrentOverlap}, {CurrentOverlap, CurrentOnly}} {
		t.Log(pair)
		must(t, p.ReloadPatroni(ctx, s, pair[0], pair[1]))
	}
}
