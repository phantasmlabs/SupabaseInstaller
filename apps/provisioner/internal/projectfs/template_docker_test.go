//go:build integration

package projectfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/internal/contracts"
)

// Opt-in: actual Compose bind mounts, Edge Runtime requests and a disposable
// PostgreSQL volume. No published ports or access to existing projects.
func TestDockerTemplateRepair(t *testing.T) {
	if os.Getenv("SBI_DOCKER_TEMPLATE_TEST") != "1" {
		t.Skip("opt in to the Docker template drill")
	}
	snapshot, err := officialtemplate.SelectedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	var previous officialtemplate.Snapshot
	var legacy []byte
	if cache := os.Getenv("SBI_RELEASE_CACHE"); cache != "" {
		src, err := officialtemplate.New(cache, nil)
		if err != nil {
			t.Fatal(err)
		}
		deployment := officialtemplate.DeployedSource{Source: src}
		previous, err = deployment.Resolve(t.Context(), "self-hosted/v0.8.6", false)
		if err != nil {
			t.Fatal(err)
		}
		reviewed, err := deployment.Resolve(t.Context(), "self-hosted/latest", true)
		if err != nil || reviewed.SHA256 != snapshot.SHA256 {
			t.Fatalf("unreviewed target: %v", err)
		}
		legacy = previous.Files[mainWorker]
	} else if legacy = mustRead(t, os.Getenv("SBI_LEGACY_WORKER")); fmt.Sprintf("%x", sha256.Sum256(legacy)) != legacyDigests[mainWorker] {
		t.Fatal("unexpected legacy worker")
	}
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	project := fmt.Sprintf("repair-%d", time.Now().UnixNano())
	dir, err := root.ProjectPath(project)
	if err != nil {
		t.Fatal(err)
	}
	compose := func(image string) []byte {
		return []byte(fmt.Sprintf(`services:
  functions:
    image: supabase/edge-runtime:%s
    command: ["start", "--main-service", "/home/deno/functions/main"]
    volumes:
      - ./volumes/functions:/home/deno/functions:ro
      - modules:/root/.cache/deno
    env_file: ./.manager-runtime/current/.env.functions
    mem_limit: 1g
  probe:
    image: busybox:1.37.0
    command: ["sleep", "600"]
  db:
    image: postgres:16
    environment:
      POSTGRES_PASSWORD: disposable-test-password
    volumes:
      - pg:/var/lib/postgresql/data
volumes:
  pg: {}
  modules: {}
`, image))
	}
	old := RuntimeFiles{Compose: compose("v1.74.0"), FunctionsEnv: []byte("CUSTOM_SETTING=preserved\n"),
		TemplateFiles: map[string][]byte{mainWorker: legacy, "volumes/db/_supabase.sql": []byte("select 1;")}}
	if previous.Ref != "" {
		old.TemplateFiles = previous.Files
		old.Compose = compose("v1.79.2")
	}
	stage := func(files RuntimeFiles) (RuntimeRef, func() error) {
		t.Helper()
		ref, restore, commit, err := root.StageRuntimeFilesWithRef(project, files)
		if err != nil {
			t.Fatal(err)
		}
		if err := commit(); err != nil {
			t.Fatal(err)
		}
		return ref, restore
	}
	original, _ := stage(old)
	ref, err := root.CurrentRuntimeFiles(project)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
		defer cancel()
		prefix := []string{"compose", "--project-name", project, "--project-directory", dir, "--file", ref.ComposeFile}
		out, err := exec.CommandContext(ctx, "docker", append(prefix, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("compose %s: %v: %.600s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	defer run("down", "--volumes", "--timeout", "3")
	user := filepath.Join(dir, "volumes/functions/hello/index.ts")
	if err := os.MkdirAll(filepath.Dir(user), 0700); err != nil {
		t.Fatal(err)
	}
	code := []byte(`Deno.serve(()=>new Response("customer-"+Deno.env.get("CUSTOM_SETTING")))`)
	if err := os.WriteFile(user, code, 0600); err != nil {
		t.Fatal(err)
	}
	sql := func(q string) string {
		return run("exec", "-T", "db", "psql", "-U", "postgres", "-Atq", "-v", "ON_ERROR_STOP=1", "-c", q)
	}
	check := func(candidate RuntimeRef, expected []byte, rows string) {
		t.Helper()
		run("up", "--pull", "never", "-d", "--force-recreate")
		run("exec", "-T", "db", "sh", "-ec", "for i in $(seq 1 40); do pg_isready -h 127.0.0.1 -U postgres && exit 0; sleep 1; done; exit 1")
		run("exec", "-T", "probe", "sh", "-ec", `for i in $(seq 1 50); do test "$(wget -T 3 -qO- http://functions:9000/hello)" = customer-preserved && exit 0; sleep 1; done; exit 1`)
		if err := candidate.VerifyTemplate(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(mustRead(t, user), code) {
			t.Fatal("user source changed")
		}
		sum := run("exec", "-T", "functions", "sha256sum", "/home/deno/functions/main/index.ts")
		if !strings.HasPrefix(sum, fmt.Sprintf("%x ", sha256.Sum256(expected))) {
			t.Fatal("mounted worker differs")
		}
		if rows != "" && sql("select string_agg(id::text, ',' order by id) from orders") != rows {
			t.Fatal("business rows changed")
		}
		t.Log("verified mounted worker, customer function, settings and rows", rows)
	}
	check(original, legacy, "")
	sql("create table orders(id int primary key);insert into orders values(1)")
	timeout, memory := 123000, 321
	next := old
	next.Compose = compose("v1.79.2")
	if previous.Ref != "" {
		if err := snapshot.CheckTransition(previous.Ref, previous.SHA256); err != nil {
			t.Fatal(err)
		}
		svc := map[string]any{"image": "supabase/edge-runtime:v1.82.0"}
		if err := snapshot.PinCompose(map[string]any{"services": map[string]any{"functions": svc}}); err != nil {
			t.Fatal(err)
		}
		next.Compose = compose(strings.TrimPrefix(svc["image"].(string), "supabase/edge-runtime:"))
	}
	next.SyncTemplate = true
	next.PreviousTemplateSHA256 = previous.SHA256
	next.TemplateFiles = snapshot.Files
	next.Functions = contracts.FunctionsConfig{WorkerTimeoutMs: &timeout, MemoryLimitMb: &memory}
	expected, err := workerSource(snapshot.Files[mainWorker], next.Functions)
	if err != nil {
		t.Fatal(err)
	}
	updated, restore := stage(next)
	check(updated, expected, "1")
	sql("insert into orders values(2)")
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	check(original, legacy, "1,2")
	sql("insert into orders values(3)")
	updated, _ = stage(next)
	check(updated, expected, "1,2,3")
	sql("insert into orders values(4)")
	if previous.Ref != "" {
		next.VisitCached = func(visit func(map[string][]byte)) error { visit(previous.Files); return nil }
	}
	next.PreviousTemplateSHA256 = snapshot.SHA256
	next.PreviousFunctions = next.Functions
	path := filepath.Join(dir, mainWorker)
	configuredLegacy, err := workerSource(legacy, next.PreviousFunctions)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, configuredLegacy, 0600); err != nil {
		t.Fatal(err)
	}
	repaired, _ := stage(next)
	check(repaired, expected, "1,2,3,4")
	if err := os.WriteFile(path, append(configuredLegacy, []byte("// local edit")...), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := root.StageRuntimeFilesWithRef(project, next); err == nil || !strings.Contains(err.Error(), "runtime file conflict: "+mainWorker) {
		t.Fatalf("expected conflict: %v", err)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(dir, snapshotDir, mainWorker)), snapshot.Files[mainWorker]) || !bytes.HasSuffix(mustRead(t, path), []byte("// local edit")) {
		t.Fatal("custom source or snapshot changed")
	}
}
