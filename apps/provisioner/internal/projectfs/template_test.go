package projectfs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestTemplateCommitRejectsConcurrentEditsAndLinks(t *testing.T) {
	root := t.TempDir()
	const first = "volumes/api/a.yml"
	const second = "volumes/api/b.yml"
	initial := map[string][]byte{first: []byte("one"), second: []byte("two")}
	if err := copyOfficialTemplate(root, initial); err != nil {
		t.Fatal(err)
	}
	next := RuntimeFiles{TemplateFiles: map[string][]byte{first: []byte("new one"), second: []byte("new two")}}
	plan, err := planTemplate(root, next, false)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, second)
	if err := os.WriteFile(path, []byte("operator"), 0600); err != nil {
		t.Fatal(err)
	}
	if plan.apply() == nil {
		t.Fatal("concurrent edit overwritten")
	}
	for name, want := range map[string]string{first: "one", second: "operator", snapshotDir + first: "one", snapshotDir + second: "two"} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %s, %v", name, got, err)
		}
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "volumes", "functions")); err != nil {
		t.Fatal(err)
	}
	next.TemplateFiles[mainWorker] = []byte("worker")
	if _, err := planTemplate(root, next, false); err == nil {
		t.Fatal("accepted symlink in managed path")
	}
}

func TestWorkerLimitsRejectInvalidValuesAndUnknownSource(t *testing.T) {
	for _, value := range []int{0, 999, 3600001} {
		if field, _ := (contracts.FunctionsConfig{WorkerTimeoutMs: &value}).WorkerLimitsError(); field != "functions.workerTimeoutMs" {
			t.Fatal(value)
		}
	}
	for _, value := range []int{0, 15, 4097} {
		if field, _ := (contracts.FunctionsConfig{MemoryLimitMb: &value}).WorkerLimitsError(); field != "functions.memoryLimitMb" {
			t.Fatal(value)
		}
	}
	value := 256
	if _, err := workerSource([]byte("new upstream layout"), contracts.FunctionsConfig{MemoryLimitMb: &value}); err == nil {
		t.Fatal("unsupported main worker accepted")
	}
}

func TestRealtimeEntryNonRootAndModeRollback(t *testing.T) {
	root := t.TempDir()
	const name = "volumes/realtime/docker-entrypoint.sh"
	files := RuntimeFiles{TemplateFiles: map[string][]byte{name: []byte("#!/bin/sh\nexit 0\n")}}
	if err := copyOfficialTemplate(root, files.TemplateFiles); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, name)
	check := func(want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("want %o, got %v (%v)", want, info, err)
		}
	}
	check(0755)
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	plan, err := planTemplate(root, files, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = plan.apply(); err != nil {
		t.Fatal(err)
	}
	check(0755)
	if err = plan.rollback(); err != nil {
		t.Fatal(err)
	}
	check(0700)
	if err = os.WriteFile(path, []byte("operator edit"), 0700); err != nil {
		t.Fatal(err)
	}
	plan, err = planTemplate(root, files, false)
	if err == nil || plan != nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("edited script must stay private: %v", err)
	}
}

func TestSameReleaseRepairFromHistory(t *testing.T) {
	for _, missing := range []bool{true, false} {
		root := t.TempDir()
		old := []byte("const workerTimeoutMs = 60000\nconst memoryLimitMb = 150\nEdgeRuntime.userWorkers.create({})")
		next := []byte("// next\nconst workerTimeoutMs = 400_000\nconst memoryLimitMb = 256\nEdgeRuntime.userWorkers.create({})")
		data := map[string][]byte{mainWorker: next}
		if err := copyOfficialTemplate(root, data); err != nil {
			t.Fatal(err)
		}
		snapshot := filepath.Join(root, snapshotDir, mainWorker)
		if missing {
			if err := os.Remove(snapshot); err != nil {
				t.Fatal(err)
			}
		}
		limit := 321
		cfg := contracts.FunctionsConfig{MemoryLimitMb: &limit}
		live, _ := workerSource(old, cfg)
		path := filepath.Join(root, mainWorker)
		if err := os.WriteFile(path, live, 0600); err != nil {
			t.Fatal(err)
		}
		files := RuntimeFiles{TemplateFiles: data, PreviousFunctions: cfg, Functions: cfg, SyncTemplate: true,
			VisitCached: func(visit func(map[string][]byte)) error { visit(map[string][]byte{mainWorker: old}); return nil }}
		plan, err := planTemplate(root, files, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := plan.apply(); err != nil {
			t.Fatal(err)
		}
		want, _ := workerSource(next, cfg)
		if !bytes.Equal(mustRead(t, path), want) || !bytes.Equal(mustRead(t, snapshot), next) {
			t.Fatal("wrong repaired release")
		}
		again, err := planTemplate(root, files, false)
		if err != nil || len(again.changes) != 0 {
			t.Fatalf("not idempotent: %v", err)
		}
		if err := plan.rollback(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(mustRead(t, path), live) {
			t.Fatal("wrong restored source")
		}
		if _, err := os.Stat(snapshot); os.IsNotExist(err) != missing {
			t.Fatal("snapshot rollback mismatch")
		}
		if err := os.WriteFile(path, append(live, []byte("// custom")...), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := planTemplate(root, files, false); err == nil || !strings.Contains(err.Error(), mainWorker) {
			t.Fatal("custom worker accepted")
		}
	}
}

func TestVerifyDetectsDriftEvenOnUnchangedPaths(t *testing.T) {
	root := t.TempDir()
	const name = "volumes/api/config"
	files := RuntimeFiles{TemplateFiles: map[string][]byte{name: []byte("original")}}
	if err := copyOfficialTemplate(root, files.TemplateFiles); err != nil {
		t.Fatal(err)
	}
	plan, err := planTemplate(root, files, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.apply(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name), []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.verify(); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatal("missed changed live file")
	}
}

func TestPreviewWithoutBaselineIsReadOnly(t *testing.T) {
	root := t.TempDir()
	const name = "volumes/api/kong.yml"
	if err := copyOfficialTemplate(root, map[string][]byte{name: []byte("old")}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	diff, err := PreviewTemplate(root, RuntimeFiles{TemplateFiles: map[string][]byte{name: []byte("new"), "volumes/api/new": []byte("added")}})
	if err != nil || diff.BaselineVerified || diff.Changes[name] != "conflict" || diff.Changes["volumes/api/new"] != "added" || string(mustRead(t, path)) != "local" {
		t.Fatal(diff, err)
	}
}
