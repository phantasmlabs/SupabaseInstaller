//go:build integration

package hawriter

import (
	"bufio"
	"context"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

// Simulate Patroni's HTTPS /primary and a long-running SQL connection.
// Deliberately report HTTP 200 on A using B's otherwise trusted certificate.
const fixture = `
const fs = require('fs')
const options = {
  key: fs.readFileSync('/cert/pg-server.key'),
  cert: fs.readFileSync('/cert/pg-server.crt'),
}
require('https').createServer(options, (req, res) => {
  res.writeHead(req.url === '/primary' && fs.existsSync('/cert/writer') ? 200 : 503)
  res.end()
}).listen(8008)
require('net').createServer(c => c.write(process.argv[1]+"\n")).listen(5432)
`

func TestEnvoy(t *testing.T) {
	if os.Getenv("HA_WRITER_LAB") != "1" {
		t.Skip()
	}
	tmp := t.TempDir()
	q := request(t)
	scope := q.DCS.Workspace.Scope
	bundle, err := hapki.IssuePostgres(scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	net := run("network", "create", "--internal", scope)
	defer run("network", "rm", net)
	mark := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tmp, name, "writer"), []byte("primary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bundle[0] = bundle[1]
	for i, b := range bundle {
		name := "pg-" + string(rune('a'+i))
		dir := filepath.Join(tmp, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for filename, data := range b {
			if err := os.WriteFile(filepath.Join(dir, filename), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if name != "pg-c" {
			mark(name)
		}
		id := run("run", "--pull=never", "-d", "--user", "0", "--network", net, "--network-alias", name,
			"--mount", "type=bind,src="+dir+",dst=/cert,readonly", "--entrypoint", "node",
			"supabase/postgres-meta:v0.100.1", "-e", fixture, name)
		defer run("rm", "-f", id)
	}
	cert := filepath.Join(tmp, ".ha-trust-a", q.DCS.Trust.ID, "postgres")
	if err := os.MkdirAll(cert, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cert, "pg-ca.crt"), bundle[0]["pg-ca.crt"], 0600); err != nil {
		t.Fatal(err)
	}
	r := Runner{Root: tmp, Image: run("image", "inspect", "--format", "{{.Id}}", "envoyproxy/envoy:v1.39.6")}
	id := scope + "-writer-a"
	stop := q
	stop.Action, stop.DCS.Action, stop.Leader = "stop", "stop", ""
	defer func() {
		if err := r.Apply(t.Context(), stop); err != nil {
			t.Error(err)
		}
	}()
	for _, op := range []string{"probe", "start", "start", "check"} {
		q.Action = op
		if err := r.Apply(t.Context(), q); err != nil {
			t.Fatal(op, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "exec", id, "/usr/bin/bash", "-c",
		`exec 3<>/dev/tcp/127.0.0.1/5432; read -rt 3 backend <&3 && echo "$backend"; read -rt 6 ignored <&3; [[ $? -eq 1 ]]`)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	backend, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || backend != "pg-b\n" {
		t.Fatal("unexpected initial target", backend, err)
	}
	if err := os.Remove(filepath.Join(tmp, "pg-b", "writer")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal("old connection survived demotion", err)
	}
	probe := func() string {
		return run("exec", id, "/usr/bin/bash", "-c", `exec 3<>/dev/tcp/127.0.0.1/5432; read -rt 3 backend <&3; echo "$backend"`)
	}
	if got := probe(); got != "" {
		t.Fatal("unexpected fallback without a leader", got)
	}
	mark("pg-c")
	q.Leader = "C"
	if err := r.Apply(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if got := probe(); got != "pg-c" {
		t.Fatal("wrong backend", got)
	}
}

// Model a gate that keeps accepting TCP while withholding the DB stream.
// Its old session deliberately remains open so Envoy has to terminate it.
func TestEnvoyGated(t *testing.T) {
	if os.Getenv("HA_WRITER_LAB") != "1" {
		t.Skip()
	}
	q := gatedRequest(t)
	scope := q.DCS.Workspace.Scope
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		out, e := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if e != nil {
			t.Fatal(e, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	network := run("network", "create", "--internal", scope)
	defer run("network", "rm", network)
	r := Runner{Root: t.TempDir(), Image: run("image", "inspect", "--format", "{{.Id}}", "envoyproxy/envoy:v1.39.6")}
	const gate = `
 const fs = require("fs")
 require("net").createServer(c=> {
   c.on("error",()=>{})
   c.once("data",d=>{
     if (!fs.existsSync("/tmp/allow")) return c.end("N")
     if (d.toString("hex")==="0000000804d2162f") return c.write("S")
     c.write(process.argv[1]+"\n")
   })
 }).listen(Number(process.argv[2]))
 `
	var ids [3]string
	for i, p := range q.DCS.Workspace.Placements {
		port := strconv.Itoa(p.WriterPort)
		id := run("run", "-d", "--pull=never", "--network", network, "--entrypoint", "node", "supabase/postgres-meta:v0.100.1", "-e", gate, p.NodeID, port)
		ids[i] = id
		defer run("rm", "-f", id)
		ip := run("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", id)
		r.Gates[i] = netip.MustParseAddrPort(ip + ":" + port)
	}
	run("exec", ids[1], "touch", "/tmp/allow")
	id := scope + "-writer-a"
	stop := q
	stop.Action, stop.DCS.Action, stop.Leader = "stop", "stop", ""
	defer func() {
		if e := r.Apply(t.Context(), stop); e != nil {
			t.Error(e)
		}
	}()
	if e := r.PrepareGated(t.Context(), q); e != nil {
		t.Fatal(e)
	}
	q.Action = "check"
	if e := r.Apply(t.Context(), q); e != nil {
		t.Fatal(e)
	}
	if e := r.PrepareGated(t.Context(), q); e != nil {
		t.Fatal(e)
	}
	const probe = `exec 3<>/dev/tcp/127.0.0.1/5432 || exit 1; printf x >&3; read -rt 3 backend <&3 2>/dev/null; echo "$backend"`
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "exec", id, "/usr/bin/bash", "-c", probe+`; read -rt 6 ignored <&3; [[ $? -eq 1 ]]`)
	out, e := cmd.StdoutPipe()
	if e != nil {
		t.Fatal(e)
	}
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	if got, e := bufio.NewReader(out).ReadString('\n'); e != nil || got != "b\n" {
		t.Fatal("wrong initial target", got, e)
	}
	run("exec", ids[1], "rm", "/tmp/allow")
	if e = cmd.Wait(); e != nil {
		t.Fatal("session not revoked", e)
	}
	test := func() string { return run("exec", id, "/usr/bin/bash", "-c", probe) }
	if got := test(); got != "" {
		t.Fatal("fallback", got)
	}
	run("exec", ids[2], "touch", "/tmp/allow")
	q.Action, q.Leader = "check", "C"
	if e = r.Apply(t.Context(), q); e != nil {
		t.Fatal(e)
	}
	if got := test(); got != "c" {
		t.Fatal("wrong successor", got)
	}
}
