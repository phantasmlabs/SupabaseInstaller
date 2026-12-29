package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestStagingCredentialACL(t *testing.T) {
	// Root owner, exactly one named service UID, no group or world access.
	acl, err := hex.DecodeString("0200000001000400ffffffff020004007ffd000004000000ffffffff10000400ffffffff20000000ffffffff")
	if err != nil || !serviceACL(acl, 64895, 4) || serviceACL(acl, 64894, 4) || serviceACL(acl, 64895, 5) ||
		serviceACL(acl[:len(acl)-1], 64895, 4) || serviceACL(append(acl, acl[12:20]...), 64895, 4) {
		t.Fatal("unexpected credential ACL policy")
	}
	for _, i := range []int{0, 4, 6, 12, 14, 16, 22, 30, 38} {
		edit := append([]byte(nil), acl...)
		edit[i] ^= 4
		if serviceACL(edit, 64895, 4) {
			t.Fatalf("accepted modified ACL at offset %d", i)
		}
	}
}

func TestStagingCredentialFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upgrade-key")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := openStagingCredential(dir)
	if err != nil {
		t.Fatal(err)
	}
	key.Close()
	reject := func() {
		t.Helper()
		if f, err := openStagingCredential(dir); err == nil {
			f.Close()
			t.Fatal("accepted an unsafe credential")
		}
	}
	if err := os.Chmod(path, 0440); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+".other"); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".other", path); err != nil {
		t.Fatal(err)
	}
	reject()
}
