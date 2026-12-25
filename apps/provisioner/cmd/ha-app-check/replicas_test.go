package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"supabase-manager/apps/provisioner/internal/haapp"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

func TestStageSeatReplicas(t *testing.T) {
	var a contracts.HAAllocation
	var s contracts.HAServer
	if !readRecord(allocationFile, &a) || !readRecord(serverFile, &s) {
		t.Fatal("bad fixture")
	}
	in, err := sampleInput(a, s, testSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, plan := range []string{"postgrest", "functions"} {
		for i := range a.Plan.Services {
			if a.Plan.Services[i].Name == plan {
				a.Plan.Services[i].Replicas = [3]int{3, 1, 2}
			}
		}
	}
	rebuild := func() {
		// Recompute the digest of a synthetic immutable allocation using the same projection as the Manager.
		raw, err := json.Marshal(map[string]any{"id": a.ID, "stageId": a.StageID, "scope": a.Scope, "createdAt": a.CreatedAt.UTC(), "plan": a.Plan, "members": a.Members, "database": a.Database})
		if err != nil {
			t.Fatal(err)
		}
		data := jsontext.Value(raw)
		if err := data.Canonicalize(); err != nil {
			t.Fatal(err)
		}
		a.ConfigSHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
		s, err = habootstrap.NewServer(a, s.Slug, s.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Opt-in direct clients use the same private writer endpoints. An
	// application generation must never publish a second PostgreSQL port.
	a.Plan.Ingress.Direct = "writer"
	a.Plan.Budget.DirectClients = 1
	rebuild()
	for idx, m := range s.Members {
		root, err := projectfs.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		c, err := haapp.Stage(root, s, a, m.NodeID, m.Generation, in)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := c.Commit()
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(ref.ComposeFile)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct{ Services map[string]map[string]any }
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if _, ok := doc.Services["db"]; ok || doc.Services["ha-admin"]["ports"] != nil {
			t.Fatal("unexpected direct database exposure")
		}
		count := []int{3, 1, 2}[idx]
		for _, name := range []string{"rest", "functions"} {
			svc := doc.Services[name]
			deploy, _ := svc["deploy"].(map[string]any)
			if svc == nil || svc["container_name"] != nil || svc["ports"] != nil || count == 1 && deploy != nil || count > 1 && deploy["replicas"] != count {
				t.Fatalf("incorrect placement: %s %s", m.Seat, name)
			}
		}
		if count > 1 {
			volumes := doc.Services["functions"]["volumes"].([]any)
			if volumes[0] != "./volumes/functions:/home/deno/functions:ro,z" || volumes[1] != "/root/.cache/deno" {
				t.Fatal("unsafe shared functions state")
			}
		}
		if os.Getenv("HA_APP_COMPOSE_TEST") == "1" {
			cmd := exec.CommandContext(t.Context(), "docker", "compose", "--file", ref.ComposeFile, "--env-file", ref.EnvFile, "--project-directory", ref.Dir, "config", "--format", "json")
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			var normalized struct {
				Services map[string]struct {
					Deploy        struct{ Replicas int }
					ContainerName string `json:"container_name"`
				}
			}
			if err = json.Unmarshal(out, &normalized); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"rest", "functions"} {
				svc, ok := normalized.Services[name]
				if !ok || svc.ContainerName != "" || max(1, svc.Deploy.Replicas) != count {
					t.Fatalf("Compose replica mismatch for %s at %s", name, m.Seat)
				}
			}
		}
		if os.Getenv("HA_APP_CREATE_TEST") == "1" {
			verifyCreated(t, ref.ComposeFile, ref.EnvFile, ref.Dir, count)
		}
		if os.Getenv("HA_APP_LIVE_TEST") == "1" {
			if err := exercise(t.Context(), ref, count, count, in.Secrets.DatabasePassword, os.Getenv("HA_APP_GATEWAY_TEST") == "1"); err != nil {
				t.Fatalf("live seat %s: %v", m.Seat, err)
			}
			t.Logf("seat %s: %d replicas per service healthy, both HTTP passes complete", m.Seat, count)
		}
		if err := c.Discard(); err != nil {
			t.Fatal(err)
		}
	}
	for i := range a.Plan.Services {
		if a.Plan.Services[i].Name == "gateway" {
			a.Plan.Services[i].Replicas[0] = 2
		}
	}
	rebuild()
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err = haapp.Stage(root, s, a, s.Members[0].NodeID, s.Members[0].Generation, in); err == nil {
		t.Fatal("scaled host-port listener")
	}
}

// Use local images and a random project. Never start a database, connect to
// the synthetic writer or publish ports on the host.
func verifyCreated(t *testing.T, file, env, dir string, count int) {
	t.Helper()
	var nonce [16]byte
	rand.Read(nonce[:])
	base := []string{"compose", "--file", file, "--env-file", env, "--project-directory", dir, "--project-name", fmt.Sprintf("sbi-replicas-%x", nonce)}
	run := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "docker", append(base, args...)...).Output()
	}
	defer func() {
		if _, err := run("down", "--volumes"); err != nil {
			t.Error("temporary project cleanup failed", base[len(base)-1])
		}
	}()
	if _, err := run("up", "--no-start", "--no-deps", "--no-build", "--pull", "never", "rest", "functions"); err != nil {
		t.Fatal("cannot create isolated services", err)
	}
	for _, name := range []string{"rest", "functions"} {
		ids, err := run("ps", "--all", "--quiet", name)
		if err != nil || len(strings.Fields(string(ids))) != count {
			t.Fatalf("expected %d %s containers", count, name)
		}
	}
}
