package nodeagent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTakeoverOptInAndIsolation(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	state, root, writer := filepath.Join(base, "identity"), filepath.Join(base, "projects"), filepath.Join(base, "writer")
	for _, d := range []string{state, root, writer, filepath.Join(root, "nested")} {
		if e := os.Mkdir(d, 0700); e != nil {
			t.Fatal(e)
		}
	}
	t.Setenv("NODE_HA_TAKEOVER_DIR", "")
	if s, e := configuredTakeover(state, root, "b", 2); s != nil || e != nil {
		t.Fatal(e)
	}
	t.Setenv("NODE_HA_TAKEOVER_DIR", t.TempDir())
	t.Setenv("NODE_RUNTIME", "")
	if _, e := configuredTakeover(state, root, "b", 2); e == nil {
		t.Fatal("read-only node armed")
	}
	t.Setenv("NODE_RUNTIME", "enabled")
	t.Setenv("NODE_HA_WRITER_DIR", writer)
	for _, d := range []string{state, root, writer, base, filepath.Join(root, "nested")} {
		t.Setenv("NODE_HA_TAKEOVER_DIR", d)
		if _, e := configuredTakeover(state, root, "b", 2); e == nil || e.Error() != "overlapping takeover directory" {
			t.Fatal(d, e)
		}
	}
	t.Setenv("NODE_HA_TAKEOVER_DIR", t.TempDir())
	if _, e := configuredTakeover(state, root, "b", 2); e == nil {
		t.Fatal("empty credentials accepted")
	}
}
