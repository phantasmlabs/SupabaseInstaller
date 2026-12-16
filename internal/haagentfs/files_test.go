package haagentfs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPublishNeverReplacesOrEscapes(t *testing.T) {
	root := t.TempDir()
	parent, err := OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(parent)
	child, err := PrivateDir(parent, "child", true)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(child)
	if !SameDir(parent, child, "child") || Lock(t.Context(), child) != nil {
		t.Fatal("private directory unavailable")
	}
	for _, name := range []string{"", ".", "..", "../escape", "x/y", "a\x00b", filepath.Join(root, "absolute")} {
		if _, err := PrivateDir(child, name, true); err == nil || WriteNew(child, name, []byte("bad")) == nil ||
			PublishExclusive(parent, "child", parent, name) == nil || PublishExclusive(parent, name, parent, "other") == nil {
			t.Fatal("accepted a non-component name")
		}
		if _, err := ReadFile(child, name, 1024); err == nil {
			t.Fatal("accepted a non-component read")
		}
	}
	if err := PublishFile(parent, child, "fixed", []byte("original")); err != nil {
		t.Fatal(err)
	}
	if PublishFile(parent, child, "fixed", []byte("replacement")) == nil || WriteNew(child, "fixed", []byte("replacement")) == nil {
		t.Fatal("overwrote existing file")
	}
	if b, err := ReadFile(child, "fixed", 8); err != nil || string(b) != "original" {
		t.Fatal("published content changed")
	}
	if _, err := ReadFile(child, "fixed", 7); err == nil {
		t.Fatal("oversized file accepted")
	}
	if names, err := Names(parent, 1); err != nil || len(names) != 1 || names[0] != "child" {
		t.Fatal("failed publication left staging files")
	}
	if _, err := Names(child, 0); err == nil {
		t.Fatal("nonempty directory accepted")
	}
	if err := os.Symlink("child", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := PrivateDir(parent, "alias", false); err == nil || SameDir(parent, child, "alias") {
		t.Fatal("followed a symbolic link")
	}
}
