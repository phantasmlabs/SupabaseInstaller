package haworkspace

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type entry struct {
	info os.FileInfo
	data string
}

// Capture the whole test tree without following links. The only permitted
// addition on a declined cleanup is a sibling cancellation marker.
func snapshot(t *testing.T, root, ignored string) map[string]entry {
	t.Helper()
	out := map[string]entry{}
	must(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == ignored {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		item := entry{info: info}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			item.data, err = os.Readlink(path)
		case info.Mode().IsRegular():
			var b []byte
			b, err = os.ReadFile(path)
			item.data = string(b)
		}
		out[path] = item
		return err
	}))
	return out
}

func TestRefuseUnsafeWorkspaceWithoutPartialDeletion(t *testing.T) {
	for _, tc := range []string{
		"pgdata", "pgconfig", "etcd", "nested", "unknown", "modified", "missing-file", "missing-dir",
		"file-mode", "dir-mode", "base-mode", "file-symlink", "file-hardlink", "dir-symlink", "dir-swapped",
		"workspace-swapped", "workspace-symlink", "base-symlink", "receipt-missing", "receipt-corrupt",
		"receipt-symlink", "marker-symlink",
	} {
		t.Run(tc, func(t *testing.T) {
			root, r := t.TempDir(), request(t, "A")
			must(t, Apply(t.Context(), root, r))
			dir := location(root, r)
			config := filepath.Join(dir, "patroni.json")
			pg := filepath.Join(dir, "pgdata")
			out := filepath.Join(root, "outside")
			switch tc {
			case "pgdata", "pgconfig", "etcd":
				must(t, os.WriteFile(filepath.Join(dir, tc, ".state"), []byte("user data"), 0600))
			case "nested":
				must(t, os.MkdirAll(filepath.Join(dir, "etcd", "member", "snap"), 0700))
			case "unknown":
				must(t, os.WriteFile(filepath.Join(dir, "unexpected"), []byte("foreign"), 0600))
			case "modified":
				must(t, os.WriteFile(config, []byte("external edit"), 0600))
			case "missing-file":
				must(t, os.Remove(config))
			case "missing-dir":
				must(t, os.Remove(pg))
			case "file-mode":
				must(t, os.Chmod(config, 0644))
			case "dir-mode":
				must(t, os.Chmod(pg, 0755))
			case "base-mode":
				must(t, os.Chmod(filepath.Dir(dir), 0755))
			case "file-hardlink":
				must(t, os.Link(config, out))
			case "dir-swapped", "workspace-swapped":
				path := pg
				if tc == "workspace-swapped" {
					path = dir
				}
				must(t, os.Rename(path, out))
				must(t, os.Mkdir(path, 0700))
				if path == dir {
					// Identical children and file bytes, different parent.
					entries, err := os.ReadDir(out)
					must(t, err)
					for _, item := range entries {
						must(t, os.Rename(filepath.Join(out, item.Name()), filepath.Join(dir, item.Name())))
					}
				}
			case "file-symlink", "dir-symlink", "workspace-symlink", "base-symlink", "receipt-symlink":
				path := map[string]string{
					"file-symlink": config, "dir-symlink": pg, "workspace-symlink": dir,
					"base-symlink": filepath.Dir(dir), "receipt-symlink": dir + ".binding",
				}[tc]
				must(t, os.Rename(path, out))
				must(t, os.Symlink(out, path))
			case "receipt-missing":
				must(t, os.Remove(dir+".binding"))
			case "receipt-corrupt":
				record, err := os.ReadFile(dir + ".binding")
				must(t, err)
				record[len(record)-1] ^= 1
				must(t, os.WriteFile(dir+".binding", record, 0600))
			case "marker-symlink":
				must(t, os.WriteFile(out, binding(r), 0600))
				must(t, os.Symlink(out, dir+".removed"))
			}
			ignore := dir + ".removed"
			if tc == "marker-symlink" {
				ignore = ""
			}
			before := snapshot(t, root, ignore)
			for _, op := range []string{"check", "prepare", "remove", "remove"} {
				refuse(t, root, action(r, op))
				after := snapshot(t, root, ignore)
				if len(after) != len(before) {
					t.Fatal("rejected action added or removed entries")
				}
				for name, old := range before {
					got, ok := after[name]
					if !ok || !os.SameFile(got.info, old.info) || got.info.Mode() != old.info.Mode() || got.data != old.data {
						t.Fatal("rejected action modified a workspace entry")
					}
				}
			}
		})
	}
}

func TestInterruptedPrepareAndRemoval(t *testing.T) {
	for _, tc := range []string{"resume", "discard", "cancel-published", "partially-removed", "receipt-last", "foreign-data"} {
		t.Run(tc, func(t *testing.T) {
			root, r := t.TempDir(), request(t, "C")
			must(t, Apply(t.Context(), root, r))
			dir := location(root, r)
			record, err := os.ReadFile(dir + ".binding")
			must(t, err)
			var w layout
			if !w.decode(record, binding(r)) {
				t.Fatal("invalid receipt")
			}
			pending := filepath.Join(filepath.Dir(dir), w.pending())
			if tc != "cancel-published" {
				must(t, os.Rename(dir, pending))
				must(t, os.Remove(filepath.Join(pending, "etcd.json")))
			}
			switch tc {
			case "cancel-published", "partially-removed", "receipt-last":
				must(t, os.WriteFile(dir+".removed", binding(r), 0600))
				if tc == "partially-removed" {
					must(t, os.Remove(filepath.Join(pending, "pgdata")))
				} else if tc == "receipt-last" {
					names, err := os.ReadDir(pending)
					must(t, err)
					for _, item := range names {
						must(t, os.Remove(filepath.Join(pending, item.Name())))
					}
					must(t, os.Remove(pending))
				}
				refuse(t, root, r)
			case "foreign-data":
				extra := filepath.Join(pending, "etcd", "member")
				must(t, os.WriteFile(extra, []byte("keep"), 0600))
				refuse(t, root, r)
				refuse(t, root, action(r, "remove"))
				if b, err := os.ReadFile(extra); err != nil || string(b) != "keep" {
					t.Fatal("interrupted cleanup removed data")
				}
				must(t, os.Remove(extra))
				refuse(t, root, r)
			}
			refuse(t, root, action(r, "check"))
			if tc == "resume" {
				must(t, Apply(t.Context(), root, r))
				must(t, Apply(t.Context(), root, action(r, "check")))
			}
			for range 2 {
				must(t, Apply(t.Context(), root, action(r, "remove")))
			}
			refuse(t, root, r)
			names, err := os.ReadDir(filepath.Dir(dir))
			if err != nil || len(names) != 1 || names[0].Name() != r.ID+".removed" {
				t.Fatal("interrupted operation was not reclaimed")
			}
		})
	}
}

func TestRejectInvalidInputBeforeWriting(t *testing.T) {
	root, r := t.TempDir(), request(t, "A")
	bad := r
	bad.ID = "../other"
	refuse(t, root, bad)
	bad = r
	bad.NodeID = "../../other"
	refuse(t, root, bad)
	bad = r
	bad.SHA256 = strings.Repeat("e", 64)
	refuse(t, root, bad)
	refuse(t, root, action(r, "delete"))
	other := t.TempDir()
	link := filepath.Join(root, "link")
	must(t, os.Symlink(other, link))
	must(t, os.Mkdir(filepath.Join(other, "nested"), 0700))
	for _, path := range []string{"", "/", "relative", root + "/../other", link, filepath.Join(link, "nested")} {
		for _, op := range []string{"probe", "check", "prepare", "remove"} {
			refuse(t, path, action(r, op))
		}
	}
	for path, n := range map[string]int{root: 1, other: 1, filepath.Join(other, "nested"): 0} {
		entries, err := os.ReadDir(path)
		if err != nil || len(entries) != n {
			t.Fatal("invalid request wrote to disk")
		}
	}
}
