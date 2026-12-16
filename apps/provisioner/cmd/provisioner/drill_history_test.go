package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDrillHistory(t *testing.T) {
	base := t.TempDir()
	root, path := filepath.Join(base, "repo"), filepath.Join(base, "records")
	for _, p := range []string{root, path} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DATABASE_BACKUP_ROOT", root)
	for _, failure := range []error{nil, errors.New("secret path")} {
		err := recordDrill(path, "a", nil, false, false, func(w io.Writer) error {
			if failure != nil {
				io.WriteString(w, "secret")
			}
			return failure
		})
		if err != failure {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(path)
	if err != nil || len(files) != 2 {
		t.Fatal(err, len(files))
	}
	var combined string
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Join(path, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		combined += string(raw)
	}
	if strings.Contains(combined, "secret") || !strings.Contains(combined, `"verified":false`) || !strings.Contains(combined, `"verified":true`) {
		t.Fatal(combined)
	}
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{root, path, base, "relative"} {
		if recordDrill(bad, "a", nil, false, false, func(io.Writer) error { t.Fatal("started"); return nil }) == nil {
			t.Fatal(bad)
		}
	}
}

func TestDrillHistoryCLI(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "history")
	root := filepath.Join(base, "repository")
	for _, p := range []string{path, root} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DATABASE_BACKUP_ROOT", root)
	t.Setenv("DATABASE_BACKUP_KEY_FILE", filepath.Join(base, "missing-private-key"))
	args := []string{"--id", "backup1", "--history-dir", path}
	if verifyBackup(args) == nil {
		t.Fatal("accepted history without drill")
	}
	if verifyBackup(append(args, "--drill", "--history-dir", path)) == nil {
		t.Fatal("duplicate flag")
	}
	if verifyBackup(append(args, "--drill")) == nil {
		t.Fatal("missing key")
	}
	files, err := os.ReadDir(path)
	if err != nil || len(files) != 1 {
		t.Fatal(err, len(files))
	}
	data, err := os.ReadFile(filepath.Join(path, files[0].Name()))
	if err != nil || strings.Contains(string(data), base) || !strings.Contains(string(data), `"verified":false`) {
		t.Fatal(err, string(data))
	}
}
