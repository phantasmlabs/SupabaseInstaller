package hatruststore

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
)

func postgresRequest(t *testing.T) contracts.HATrustRequest {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	r := request(t, now)
	members, err := hapki.IssuePostgres(r.Scope, now)
	must(t, err)
	maps.Copy(r.Files, members[1])
	r.SHA256 = contracts.HATrustDigest(r.Files)
	return r
}

func TestPostgresPrivateDirectoryAndRetry(t *testing.T) {
	root, r := t.TempDir(), postgresRequest(t)
	dir := location(root, r)
	pg := filepath.Join(dir, pgDir)
	must(t, Apply(t.Context(), root, r))
	if st, err := os.Lstat(pg); err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
		t.Fatal("unsafe PostgreSQL directory")
	}
	for _, name := range contracts.HAPostgresTrustFiles {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatal("SQL credential outside dedicated folder")
		}
		path := filepath.Join(pg, name)
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
			t.Fatal("unsafe SQL credential")
		}
		if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, r.Files[name]) {
			t.Fatal("changed SQL credential")
		}
	}
	// Restore a pending operation with a missing leaf.
	key := filepath.Join(pg, "pg-server.key")
	must(t, os.Remove(key))
	refused(t, root, as(r, "check"))
	refused(t, root, r)
	must(t, os.Rename(dir, filepath.Join(filepath.Dir(dir), "."+r.ID+".pending")))
	must(t, Apply(t.Context(), root, r))
	before, err := os.Stat(key)
	must(t, err)
	must(t, Apply(t.Context(), root, r))
	must(t, Apply(t.Context(), root, as(r, "check")))
	if after, err := os.Stat(key); err != nil || !os.SameFile(before, after) {
		t.Fatal("retry replaced SQL key")
	}
	must(t, os.WriteFile(key, r.Files["server.key"], 0600))
	refused(t, root, as(r, "check"))
	must(t, Apply(t.Context(), root, as(r, "remove")))
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("operation directory survived cancellation")
	}
}

func TestPostgresRejectUnsafeCleanup(t *testing.T) {
	r := postgresRequest(t)
	for _, tc := range []string{"substitution", "link", "key-link", "key-mode", "unknown"} {
		t.Run(tc, func(t *testing.T) {
			root := t.TempDir()
			dir := location(root, r)
			must(t, Apply(t.Context(), root, r))
			pg := filepath.Join(dir, pgDir)
			key := filepath.Join(pg, "pg-server.key")
			switch tc {
			case "substitution", "link":
				must(t, os.Rename(pg, dir+".moved"))
				if tc == "link" {
					must(t, os.Symlink(dir+".moved", pg))
				} else {
					must(t, os.Mkdir(pg, 0700))
					for _, name := range contracts.HAPostgresTrustFiles {
						must(t, os.WriteFile(filepath.Join(pg, name), r.Files[name], 0600))
					}
				}
			case "key-link":
				must(t, os.Remove(key))
				must(t, os.Symlink(filepath.Join(dir, "client.key"), key))
			case "key-mode":
				must(t, os.Chmod(key, 0644))
			case "unknown":
				must(t, os.WriteFile(filepath.Join(pg, "foreign"), []byte("other"), 0600))
			}
			for _, action := range []string{"check", "install", "remove"} {
				refused(t, root, as(r, action))
			}
			for _, path := range []string{key, filepath.Join(dir, "client.key")} {
				if _, err := os.Lstat(path); err != nil {
					t.Fatal("partial cleanup after unsafe entry")
				}
			}
		})
	}
}

func TestPostgresResumeRemoval(t *testing.T) {
	root, r := t.TempDir(), postgresRequest(t)
	dir := location(root, r)
	must(t, Apply(t.Context(), root, r))
	must(t, os.WriteFile(dir+".removed", binding(r), 0600))
	pg := filepath.Join(dir, pgDir)
	for _, name := range contracts.HAPostgresTrustFiles {
		must(t, os.Remove(filepath.Join(pg, name)))
	}
	must(t, os.Remove(pg))
	must(t, Apply(t.Context(), root, as(r, "remove")))
	must(t, Apply(t.Context(), root, as(r, "remove")))
	refused(t, root, r)
}
