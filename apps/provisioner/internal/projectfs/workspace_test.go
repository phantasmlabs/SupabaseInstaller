package projectfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceCleanupOnlyRemovesManagedArtifactsFromSelectedProject(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	base := root.BasePath()
	selectedLog := "bee/.manager-runtime/function-logs/function-logs.db"
	removed := []string{
		"bee/.manager-runtime/.candidate-123/compose.yml",
		"bee/volumes/functions/.manager/api/staging/op-123/index.ts",
	}
	retained := []string{
		"bee/.manager-runtime/generations/generation-1/.env",
		"bee/.manager-runtime/.candidate-user/my-file",
		"bee/volumes/db/data/PG_VERSION",
		"bee/volumes/storage/object",
		"bee/volumes/functions/api/index.ts",
		"bee/volumes/functions/.manager/api/releases/release/index.ts",
		"wasp/.manager-runtime/function-logs/function-logs.db",
		"wasp/.manager-runtime/.candidate-456/compose.yml",
	}
	for _, name := range append(append([]string{selectedLog}, removed...), retained...) {
		path := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "bee/.manager-runtime/.candidate-456")
	target := filepath.Join(base, "wasp/.manager-runtime/.candidate-456")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	dirs, logs, err := root.CleanWorkspaceFiles(ctx, "bee", false)
	if err != nil || dirs != 2 || logs != 0 {
		t.Fatalf("active cleanup = %d directories, %d logs, %v", dirs, logs, err)
	}
	if _, err := os.Stat(filepath.Join(base, selectedLog)); err != nil {
		t.Fatal(err)
	}
	dirs, logs, err = root.CleanWorkspaceFiles(ctx, "bee", true)
	if err != nil || dirs != 0 || logs != 1 {
		t.Fatalf("offline cleanup = %d directories, %d logs, %v", dirs, logs, err)
	}
	for _, name := range append(removed, selectedLog) {
		if _, err := os.Stat(filepath.Join(base, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("artifact %s remains: %v", name, err)
		}
	}
	for _, name := range retained {
		if _, err := os.Stat(filepath.Join(base, name)); err != nil {
			t.Errorf("expected to retain %s: %v", name, err)
		}
	}
}
