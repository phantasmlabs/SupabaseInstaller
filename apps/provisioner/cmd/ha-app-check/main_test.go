package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/haapp"
	"supabase-manager/apps/provisioner/internal/hapooler"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

func testSnapshot(t *testing.T) officialtemplate.Snapshot {
	t.Helper()
	snapshot, err := officialtemplate.ReadSnapshot("../../../../tests/testdata/runtime", "")
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

const allocationFile = "testdata/allocation.json"
const serverFile = "testdata/server.json"

type inspect struct {
	t    *testing.T
	dirs []string
	fail bool
}

func (e *inspect) Run(_ context.Context, cmd string, args, env []string) ([]byte, error) {
	t := e.t
	if cmd != "docker" || len(env) != 0 || len(args) != 11 || args[0] != "compose" || !slices.Equal(args[7:], []string{"--project-name", "supabase-ha-app-sample", "config", "--quiet"}) {
		t.Fatalf("unexpected action %s %v", cmd, args)
	}
	dir := args[6]
	if slices.Contains(e.dirs, dir) {
		t.Fatal("shared node directory")
	}
	e.dirs = append(e.dirs, dir)
	doc, err := os.ReadFile(args[2])
	if err != nil {
		t.Fatal(err)
	}
	for _, match := range []string{"@writer.example.test:8003/", "@supavisor:5432/", "ha-admin:", "PGRST_DB_POOL:", "DB_POOL_SIZE:", "GOTRUE_DB_MAX_POOL_SIZE:"} {
		if !strings.Contains(string(doc), match) {
			t.Fatal("missing", match)
		}
	}
	if strings.Contains(string(doc), "db-config") || strings.Contains(string(doc), "@db:") {
		t.Fatal("local database remained")
	}
	script, err := os.ReadFile(filepath.Join(dir, ".manager-runtime/current/ha-pooler.exs"))
	if err != nil || !bytes.Equal(script, hapooler.Script()) {
		t.Fatal("wrong pooler startup script")
	}
	verify, err := os.ReadFile(filepath.Join(dir, ".manager-runtime/current/ha-pooler-verify.exs"))
	if err != nil || !bytes.Equal(verify, hapooler.VerifyScript()) || !strings.Contains(string(doc), "/etc/pooler/verify.exs:ro,z") {
		t.Fatal("missing read-only tenant verification")
	}
	if e.fail {
		return []byte("password-in-output"), errors.New("error")
	}
	return nil, nil
}
func TestCheckThreeGenerations(t *testing.T) {
	for _, fail := range []bool{false, true} {
		ex := &inspect{t: t, fail: fail}
		var out bytes.Buffer
		err := check(t.Context(), allocationFile, serverFile, testSnapshot(t), ex, &out)
		if fail {
			if err == nil || strings.Contains(err.Error(), "password-in-output") || out.Len() != 0 || len(ex.dirs) != 1 {
				t.Fatal("failure was not isolated")
			}
		} else if err != nil || len(ex.dirs) != 3 || !strings.Contains(out.String(), `"started":false`) {
			t.Fatal("missing successful report", err)
		}
		for _, path := range ex.dirs {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("temporary workspace retained")
			}
		}
	}
}
func TestRejectChangedManifestAndPlacement(t *testing.T) {
	var a contracts.HAAllocation
	var s contracts.HAServer
	if !readRecord(allocationFile, &a) || !readRecord(serverFile, &s) {
		t.Fatal("fixture")
	}
	in, err := sampleInput(a, s, testSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	reject := func(g int64) {
		t.Helper()
		if _, err := haapp.Stage(root, s, a, "east", g, in); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	reject(6)
	in.Configuration.Pooler.SessionPort++
	reject(5)
	in.Configuration.Pooler.SessionPort--
	a.Plan.Ingress.WriterHost = "other.example.test"
	reject(5)
	raw, _ := os.ReadFile(serverFile)
	for _, bad := range []string{strings.Replace(string(raw), "prepared", "retired", 1), strings.Replace(string(raw), "sample", "another", 1), `{"slug":"sample",` + string(raw[1:])} {
		path := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		ex := &inspect{t: t}
		if err := check(t.Context(), allocationFile, path, testSnapshot(t), ex, io.Discard); err == nil || len(ex.dirs) != 0 {
			t.Fatal("processed invalid manifest")
		}
	}
}
