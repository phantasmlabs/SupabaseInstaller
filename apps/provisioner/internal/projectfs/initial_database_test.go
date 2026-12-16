package projectfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInitialDatabaseExclusiveOwnership(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.CheckFreshDatabase("bee"); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(root.BasePath(), "bee", "volumes", "db")
	if err := os.MkdirAll(db, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(db, "_supabase.sql")
	if err := os.WriteFile(script, []byte("preserved"), 0o600); err != nil {
		t.Fatal(err)
	}
	initial, err := root.ReserveInitialDatabase("bee")
	if err != nil {
		t.Fatal(err)
	}
	defer initial.Close()
	if _, err := root.ReserveInitialDatabase("bee"); err == nil {
		t.Fatal("accepted an existing empty PGDATA")
	}
	data := filepath.Join(db, "data")
	if err := os.WriteFile(filepath.Join(data, "PG_VERSION"), []byte("17"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := initial.Remove(false); err == nil {
		t.Fatal("removed unexpected data before bootstrap started")
	}
	if err := initial.Remove(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(data); !os.IsNotExist(err) {
		t.Fatalf("owned data still present: %v", err)
	}
	if contents, err := os.ReadFile(script); err != nil || string(contents) != "preserved" {
		t.Fatalf("bootstrap scripts changed: %q, %v", contents, err)
	}
}

func TestInitialDatabaseRejectsPathReplacementAndLinks(t *testing.T) {
	for _, component := range []string{"bee", "bee/volumes", "bee/volumes/db", "bee/volumes/db/data"} {
		t.Run(component, func(t *testing.T) {
			root, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			data := filepath.Join(root.BasePath(), "bee", "volumes", "db", "data")
			if err := os.MkdirAll(filepath.Dir(data), 0o700); err != nil {
				t.Fatal(err)
			}
			initial, err := root.ReserveInitialDatabase("bee")
			if err != nil {
				t.Fatal(err)
			}
			defer initial.Close()
			path := filepath.Join(root.BasePath(), component)
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(data, 0o700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(data, "PG_VERSION")
			if err := os.WriteFile(file, []byte("restored"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := initial.Remove(true); err == nil {
				t.Fatal("accepted a substituted directory")
			}
			if contents, err := os.ReadFile(file); err != nil || string(contents) != "restored" {
				t.Fatalf("replacement data changed: %q, %v", contents, err)
			}
			if err := os.Rename(path, path+".other"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".old", path); err != nil {
				t.Fatal(err)
			}
			if err := root.CheckFreshDatabase("bee"); err == nil {
				t.Fatal("accepted a linked database path")
			}
			if err := initial.Remove(true); err == nil {
				t.Fatal("accepted a link back to the original directory")
			}
		})
	}
}
