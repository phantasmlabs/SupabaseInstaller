//go:build integration

package hapgseed

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
)

func TestLive(t *testing.T) {
	image := os.Getenv("HA_PG_SEED_IMAGE")
	if image == "" {
		t.Skip("supply cached HA_PG_SEED_IMAGE")
	}
	r := Runner{Image: image, Root: t.TempDir()}
	q := sample(t)
	certs, err := hapki.IssuePostgres(q.DCS.Trust.Scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tlsDir := filepath.Join(r.Root, ".ha-trust-"+q.DCS.Trust.NodeID, q.DCS.Trust.ID, "postgres")
	if err := os.MkdirAll(tlsDir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range certs[0] {
		if err := os.WriteFile(filepath.Join(tlsDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"-data-a", "-config-a"} {
		name := q.DCS.Workspace.Scope + suffix
		t.Cleanup(func() {
			if owned(context.Background(), docker, name, binding(q, image)) && exec.Command("docker", "volume", "rm", name).Run() != nil {
				t.Error("volume cleanup failed")
			}
		})
	}
	probe := q
	probe.Action = "probe"
	probe.Password = ""
	probe.JWTSecret = ""
	if _, err := r.Apply(t.Context(), probe); err != nil {
		t.Fatal("probe denied")
	}
	id, err := r.Apply(t.Context(), q)
	if err != nil || !contracts.ValidPGSystemID(id) {
		t.Fatal("seed failed")
	}
	if replay, err := r.Apply(t.Context(), q); err != nil || replay != id {
		t.Fatal("replay failed")
	}
	wrong := q
	wrong.JWTSecret = sample(t).JWTSecret
	if _, err := r.Apply(t.Context(), wrong); err == nil {
		t.Fatal("accepted a different signing identity on retry")
	}
	probe.Action = "check"
	if result, err := r.Apply(t.Context(), probe); err != nil || result != id {
		t.Fatal("offline check failed")
	}

	foreign := probe
	foreign.ID = sample(t).ID
	if _, err := r.Apply(t.Context(), foreign); err == nil {
		t.Fatal("accepted foreign operation")
	}
	// Simulate a lost completion marker. Owner metadata by itself must not
	// authorize fresh initialization over a populated volume.
	if err := exec.Command("docker", "run", "--network=none", "--rm", "--pull=never", "--mount", "type=volume,src="+q.DCS.Workspace.Scope+"-config-a,dst=/seed-config,volume-nocopy", "--entrypoint", "/bin/sh", image, "-ec", "mv /seed-config/.ha-seed /seed-config/.saved").Run(); err != nil {
		t.Fatal("marker fault failed")
	}
	if _, err := r.Apply(t.Context(), q); err == nil {
		t.Fatal("reinitialized populated volume")
	}
	if _, err := r.Apply(t.Context(), probe); err == nil {
		t.Fatal("verified incomplete seed")
	}
}
