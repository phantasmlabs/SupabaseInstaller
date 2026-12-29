package haapps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestStopReclaimsOnlyUnreferencedFunctionArtifacts(t *testing.T) {
	r := Runner{Root: t.TempDir()}
	q := request(t)
	q.Action, q.Password, q.JWTSecret, q.DCS.Action = "stop", "", "", "stop"
	server := q.DCS.Workspace.ServerID
	base := filepath.Join(r.Root, ".ha-functions-"+server)
	stage := func(name string, data []byte) FunctionRelease {
		t.Helper()
		f, err := r.StageFunction(server, name, data)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	old := stage("old-version", []byte("export const old = true"))
	source, err := contracts.PackHAFunction(map[string]string{"index.ts": "import './helper.ts'", "helper.ts": "export const value=1"})
	if err != nil {
		t.Fatal(err)
	}
	bundle := stage("echo", source)
	same := stage("alias", source)
	q.RequireJWT = true
	q.Releases = []contracts.HAFunctionRelease{{Name: bundle.Name, SHA256: bundle.SHA256}}
	files := []string{old.filename(), bundle.filename(), same.filename(), bundle.module("index.ts"), bundle.module("helper.ts")}
	damaged := stage("damaged", []byte("original"))
	if err := os.WriteFile(filepath.Join(base, damaged.filename()), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	link := FunctionRelease{Name: "link", SHA256: old.SHA256}.filename()
	if err := os.Symlink(damaged.filename(), filepath.Join(base, link)); err != nil {
		t.Fatal(err)
	}
	check := func(list []string, present bool) {
		t.Helper()
		for _, name := range list {
			_, err := os.Lstat(filepath.Join(base, name))
			if present && err != nil || !present && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s present=%v, err=%v", name, present, err)
			}
		}
	}
	var result []byte
	var inspectErr error
	var renamed bool
	run := func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if renamed && args[1] == "inspect" {
			return []byte(`[{"Source":"` + filepath.Join(base, old.filename()) + `"}]`), nil
		}
		if renamed && slices.Contains(args, "label="+owner) {
			return []byte(strings.Repeat("2", 64)), nil
		}
		if args[1] != "ls" || !slices.Contains(args, "--all") {
			t.Fatalf("unexpected docker command %v", args)
		}
		if slices.Contains(args, "name=^/"+q.DCS.Workspace.Scope+"-functions-") {
			return result, inspectErr
		}
		return nil, nil
	}
	inspectErr = errors.New("daemon unavailable")
	if err := r.apply(t.Context(), q, run); err == nil {
		t.Fatal("failed inventory acknowledged")
	}
	check(files, true)
	result, inspectErr = []byte(strings.Repeat("1", 64)), nil
	if err := r.apply(t.Context(), q, run); err != nil {
		t.Fatal(err)
	}
	check(files, true)
	result, renamed = nil, true
	if err := r.apply(t.Context(), q, run); err != nil {
		t.Fatal(err)
	}
	check(files, true)
	renamed = false
	if err := os.Remove(filepath.Join(base, bundle.module("index.ts"))); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.apply(t.Context(), q, run); err != nil {
			t.Fatal(err)
		}
		check(files, false)
		check([]string{link, damaged.filename()}, true)
	}
	// A rollback stages the encrypted Manager copy again.
	if stage("echo", source) != bundle {
		t.Fatal("rollback lost the release digest")
	}
	check([]string{bundle.filename(), bundle.module("index.ts"), bundle.module("helper.ts")}, true)
}
