//go:build integration

package nodeapi

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/nodeidentity"
)

// Run the actual Linux provisioner twice with an ephemeral enrolled identity.
// The Agent has neither the host Docker socket nor a route to external hosts.
// Both services must be able to wait for their dependencies and shut down.
func TestTakeoverAgentDocker(t *testing.T) {
	if os.Getenv("HA_TAKEOVER_AGENT_LIVE") != "1" {
		t.Skip("requires local lab image")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dir, doc := takeoverFixture(t, true, true)
	binary := filepath.Join(t.TempDir(), "agent")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "../../apps/provisioner/cmd/provisioner")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	network := "ha-resident-" + strings.ToLower(rand.Text())
	run := func(args ...string) string {
		t.Helper()
		out, e := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if e != nil {
			t.Fatal(e, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	run("network", "create", "--internal", network)
	defer func() {
		if e := exec.Command("docker", "network", "rm", network).Run(); e != nil {
			t.Error(e)
		}
	}()
	ip := netip.MustParseAddr(run("network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", network)).Next()
	address := netip.AddrPortFrom(ip, 9443).String()
	identity, e := nodeidentity.NewAgent(doc.NodeID, address, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	manager, e := nodeidentity.NewManager(doc.NodeID, doc.Generation, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	state, e := json.Marshal(map[string]any{"id": doc.NodeID, "address": address, "identity": identity, "grant": nodeidentity.Grant{NodeID: doc.NodeID, Generation: doc.Generation, ManagerCertificate: manager.Certificate}})
	if e != nil {
		t.Fatal(e)
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	add := func(name string, b []byte, mode int64) {
		if e := w.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(b))}); e != nil {
			t.Fatal(e)
		}
		if _, e := w.Write(b); e != nil {
			t.Fatal(e)
		}
	}
	add("identity/active.json", state, 0600)
	read := func(path string) []byte {
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	add("agent", read(binary), 0700)
	files, e := os.ReadDir(dir)
	if e != nil {
		t.Fatal(e)
	}
	for _, f := range files {
		add("takeover/"+f.Name(), read(filepath.Join(dir, f.Name())), 0600)
	}
	if e = w.Close(); e != nil {
		t.Fatal(e)
	}
	port := netip.MustParseAddrPort(doc.Replica.Address).Port()
	script := fmt.Sprintf(`set -eu
cd /tmp
umask 077
mkdir identity takeover projects
tar xf -
export NODE_STATE_DIR=/tmp/identity NODE_PROJECT_ROOT=/tmp/projects NODE_HA_TAKEOVER_DIR=/tmp/takeover
export NODE_RUNTIME=enabled PROVISIONER_MODE=node NODE_READY_FILE=/tmp/ready PROVISIONER_IMAGE_REF=local-test
export NODE_HA_ETCD_IMAGE=sha256:%s NODE_HA_STANDBY_IMAGE=sha256:%s
test "$(NODE_ACTION=check ./agent)" = ha-takeover-v1-ready
test ! -e /tmp/ready
for iteration in 1 2; do
 NODE_ACTION=serve ./agent &
 pid=$!
 for i in $(seq 1 100); do test ! -f ready || break; sleep .05; done
 test -f ready
 grep -q '0100007F:%04X .* 0A ' /proc/net/tcp
 kill -TERM "$pid"
 wait "$pid"
 test ! -e ready
done
chmod 0644 takeover/grant-signer.key
if NODE_ACTION=check ./agent; then exit 1; fi
`, strings.Repeat("a", 64), strings.Repeat("b", 64), port)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network", network, "--ip", ip.String(), "--read-only", "--tmpfs", "/tmp:exec,mode=1777", "--user", "postgres", "-i", "--entrypoint", "/bin/sh", "public.ecr.aws/supabase/postgres:17.6.1.156", "-c", script)
	cmd.Stdin = &buf
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
}
