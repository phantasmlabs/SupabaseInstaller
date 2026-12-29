//go:build integration

package haapps

import (
	"context"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

// Simulate a graceful exit inside the PID namespace. A docker stop would
// explicitly suppress the restart policy we want to exercise.
func verifyPostgRESTRecovery(t *testing.T, ctx context.Context, r Runner, q contracts.HAAppRequest) {
	t.Helper()
	m := r.member(q, "rest", 1)
	id, err := m.lookup(ctx, docker)
	if err != nil || id == "" {
		t.Fatal("lookup rest", err)
	}
	started := time.Now()
	if _, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--pid=container:"+id, "--user", currentUser(), "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only", "--entrypoint", "node", probeImage, "-e", `process.kill(1,"SIGTERM")`); err != nil {
		t.Fatal("signal PostgREST", err)
	}
	for time.Since(started) < 25*time.Second && ctx.Err() == nil {
		out, err := docker(ctx, nil, "container", "inspect", "--format", "{{.RestartCount}} {{.State.Running}} {{.HostConfig.RestartPolicy.Name}}", id)
		if err == nil && strings.TrimSpace(string(out)) == "1 true unless-stopped" && r.Apply(ctx, q) == nil {
			t.Log("PostgREST automatically restarted and passed HTTP readiness after", time.Since(started))
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("PostgREST failed to recover automatically")
}
