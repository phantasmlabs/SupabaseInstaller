package projectfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreservedProjectIsInaccessible(t *testing.T) {
	path := t.TempDir()
	dir := filepath.Join(path, "offline")
	if os.Mkdir(dir, 0700) != nil || os.WriteFile(filepath.Join(dir, "project.json"), []byte(`{"projectId":"p","slug":"offline","revision":2}`), 0600) != nil {
		t.Fatal("seed")
	}
	seal := strings.Repeat("e", 64)
	policy := "offline:p:4:" + seal
	r, err := OpenPreserving(path, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.ProjectPath("live"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Metadata("offline"); err == nil {
		t.Fatal("read preserved metadata")
	}
	if r.DeleteProjectData("offline") == nil {
		t.Fatal("allowed deletion")
	}
	if _, err := os.Stat(filepath.Join(path, ".manager-locks")); !os.IsNotExist(err) {
		t.Fatal("created a tenant lock")
	}
	if _, err := os.Stat(filepath.Join(dir, "project.json")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{policy + "," + policy, "offline:q:4:" + seal, "offline:p:0:" + seal, "offline:p:4:abc", "../offline:p:4:" + seal} {
		if other, e := OpenPreserving(path, bad); e == nil {
			other.Close()
			t.Fatal("accepted invalid preservation")
		}
	}
}
