package nodeagent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"supabase-manager/internal/hapgprimary"
)

func TestWriterRequiresExplicitRuntimeAndLocalPin(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		flag, runtime string
		fail          bool
	}{{"", "enabled", false}, {"yes", "enabled", true}, {"1", "", true}, {"1", "enabled", true}} {
		t.Setenv("NODE_HA_WRITER_INGRESS", tc.flag)
		t.Setenv("NODE_RUNTIME", tc.runtime)
		if w, err := configuredWriter(dir, dir, "b", 2); w != nil || (err != nil) != tc.fail {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestWriterUsesDedicatedState(t *testing.T) {
	parent := t.TempDir()
	state, root, separate := filepath.Join(parent, "identity"), filepath.Join(parent, "projects"), filepath.Join(parent, "identity-writer")
	nested := filepath.Join(root, "nested")
	for _, dir := range []string{state, root, separate, nested} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NODE_HA_WRITER_INGRESS", "1")
	t.Setenv("NODE_RUNTIME", "enabled")
	t.Setenv("NODE_ACTION", "check")
	for _, dir := range []string{state, root, nested, parent} {
		t.Setenv("NODE_HA_WRITER_DIR", dir)
		if _, err := configuredWriter(state, root, "node", 1); err == nil || errors.Is(err, hapgprimary.ErrWriterIngress) {
			t.Fatal("overlap reached authorization loader", dir)
		}
	}
	t.Setenv("NODE_HA_WRITER_DIR", separate)
	if _, err := configuredWriter(state, root, "node", 1); !errors.Is(err, hapgprimary.ErrWriterIngress) {
		t.Fatal("missing dedicated authorization", err)
	}
	for _, dir := range []string{state, separate} {
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Fatal("preflight mutated state", dir)
		}
	}
}
