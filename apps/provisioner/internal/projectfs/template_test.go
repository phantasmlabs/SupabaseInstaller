package projectfs

import (
	"os"
	"path/filepath"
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
	if err != nil || len(plan.changes) != 0 {
		t.Fatalf("edited script must stay private: %v", err)
	}
}
