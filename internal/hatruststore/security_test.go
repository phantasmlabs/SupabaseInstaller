package hatruststore

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestRefuseUnsafeLocationsAndNames(t *testing.T) {
	root, out, r := t.TempDir(), t.TempDir(), request(t, time.Now())
	must(t, os.Mkdir(filepath.Join(out, "projects"), 0700))
	link := filepath.Join(root, "foreign")
	must(t, os.Symlink(out, link))
	for _, unsafe := range []string{"", "/", "relative", root + "/../other", link, filepath.Join(link, "projects")} {
		for _, action := range []string{"probe", "install", "check", "remove"} {
			refused(t, unsafe, as(r, action))
		}
	}
	for _, mutate := range []func(*contracts.HATrustRequest){
		func(r *contracts.HATrustRequest) { r.ID = "../other" },
		func(r *contracts.HATrustRequest) { r.NodeID = "../../other" },
		func(r *contracts.HATrustRequest) { r.Action = "delete" },
		func(r *contracts.HATrustRequest) { r.Files["../escape"] = r.Files["client.key"] },
		func(r *contracts.HATrustRequest) {
			r.Files["client.key"] = r.Files["server.key"]
			r.SHA256 = contracts.HATrustDigest(r.Files)
		},
	} {
		changed := r
		changed.Files = maps.Clone(r.Files)
		mutate(&changed)
		refused(t, root, changed)
	}
	for _, path := range []string{root, out, filepath.Join(out, "projects")} {
		entries, err := os.ReadDir(path)
		if err != nil || path == root && len(entries) != 1 || path == out && len(entries) != 1 ||
			path != root && path != out && len(entries) != 0 {
			t.Fatal("invalid request wrote into a directory")
		}
	}
}

func TestRejectUnsafeEntriesWithoutRemovingKeys(t *testing.T) {
	r := request(t, time.Now())
	for _, tc := range []string{
		"store-link", "store-mode", "operation-link", "operation-mode", "pending-link", "binding-link",
		"marker-link", "missing-binding", "invalid-binding", "unknown-entry", "key-link", "key-hardlink",
		"key-mode", "key-directory",
	} {
		t.Run(tc, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			must(t, Apply(t.Context(), root, r))
			dir := location(root, r)
			base := filepath.Dir(dir)
			key := filepath.Join(dir, "client.key")
			sentinel := filepath.Join(outside, "sentinel")
			must(t, os.WriteFile(sentinel, []byte("unrelated"), 0600))
			switch tc {
			case "store-link", "operation-link":
				path := dir
				if tc == "store-link" {
					path = base
				}
				real := filepath.Join(outside, "real")
				must(t, os.Rename(path, real))
				must(t, os.Symlink(real, path))
			case "store-mode":
				must(t, os.Chmod(base, 0755))
			case "operation-mode":
				must(t, os.Chmod(dir, 0755))
			case "pending-link":
				must(t, os.Symlink(outside, filepath.Join(base, "."+r.ID+".pending")))
			case "binding-link":
				must(t, os.Rename(dir+".binding", sentinel))
				must(t, os.Symlink(sentinel, dir+".binding"))
			case "marker-link":
				must(t, os.Symlink(sentinel, dir+".removed"))
			case "missing-binding":
				must(t, os.Remove(dir+".binding"))
			case "invalid-binding":
				must(t, os.WriteFile(dir+".binding", []byte("invalid"), 0600))
			case "unknown-entry":
				must(t, os.WriteFile(filepath.Join(dir, ".keep"), []byte("unrelated"), 0600))
			case "key-link":
				must(t, os.Remove(key))
				must(t, os.Symlink(sentinel, key))
			case "key-hardlink":
				must(t, os.Remove(key))
				must(t, os.Link(sentinel, key))
			case "key-mode":
				must(t, os.Chmod(key, 0644))
			case "key-directory":
				must(t, os.Remove(key))
				must(t, os.Mkdir(key, 0700))
			}
			before, err := os.ReadFile(sentinel)
			must(t, err)
			for _, action := range []string{"install", "check", "remove"} {
				refused(t, root, as(r, action))
			}
			after, err := os.ReadFile(sentinel)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("unrelated file altered")
			}
			if data, err := os.ReadFile(filepath.Join(dir, "peer.key")); err != nil || !bytes.Equal(data, r.Files["peer.key"]) {
				t.Fatal("unsafe cleanup modified another credential")
			}
		})
	}
}

func TestOperationCannotAdoptOrRemoveSubstitutedDirectory(t *testing.T) {
	root, r := t.TempDir(), request(t, time.Now())
	other := r
	other.ID = strings.Repeat("e", 32)
	must(t, Apply(t.Context(), root, r))
	must(t, Apply(t.Context(), root, other))
	dir, second := location(root, r), location(root, other)
	must(t, os.Rename(dir, dir+".moved"))
	refused(t, root, r)
	must(t, os.Rename(second, dir))
	for _, action := range []string{"install", "check", "remove"} {
		refused(t, root, as(r, action))
	}
	must(t, os.Rename(dir, second))
	must(t, os.Rename(dir+".moved", dir))
	must(t, Apply(t.Context(), root, as(r, "remove")))
	must(t, Apply(t.Context(), root, as(other, "check")))
}

func TestInterruptedInstallAndRemove(t *testing.T) {
	r := request(t, time.Now())
	for _, tc := range []string{"resume", "cancel", "damaged", "interrupted-removal"} {
		t.Run(tc, func(t *testing.T) {
			root := t.TempDir()
			must(t, Apply(t.Context(), root, r))
			dir := location(root, r)
			pending := filepath.Join(filepath.Dir(dir), "."+r.ID+".pending")
			must(t, os.Remove(filepath.Join(dir, "client.key")))
			switch tc {
			case "resume", "cancel":
				must(t, os.Rename(dir, pending))
			case "damaged":
				must(t, os.Truncate(filepath.Join(dir, "gateway.key"), 0))
				must(t, os.WriteFile(filepath.Join(dir, "peer.crt"), []byte("corrupt"), 0600))
			case "interrupted-removal":
				must(t, os.WriteFile(dir+".removed", binding(r), 0600))
			}
			refused(t, root, as(r, "check"))
			if tc == "resume" {
				must(t, Apply(t.Context(), root, r))
				must(t, Apply(t.Context(), root, as(r, "check")))
			} else if tc != "cancel" {
				refused(t, root, r)
			}
			must(t, Apply(t.Context(), root, as(r, "remove")))
			must(t, Apply(t.Context(), root, as(r, "remove")))
			refused(t, root, r)
			for _, path := range []string{dir, pending, dir + ".binding"} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("interrupted state remained after removal")
				}
			}
		})
	}
}

func TestRemoveExpiredCredentials(t *testing.T) {
	root, expired := t.TempDir(), request(t, time.Now().Add(-48*time.Hour))
	dir := location(root, expired)
	must(t, os.MkdirAll(dir, 0700))
	base, err := os.Open(filepath.Dir(dir))
	must(t, err)
	current, err := os.Open(dir)
	must(t, err)
	proof, err := ownerRecord(int(base.Fd()), int(current.Fd()), binding(expired))
	must(t, err)
	must(t, current.Close())
	must(t, base.Close())
	must(t, os.WriteFile(dir+".binding", proof, 0600))
	for name, data := range expired.Files {
		must(t, os.WriteFile(filepath.Join(dir, name), data, 0600))
	}
	for _, action := range []string{"probe", "install", "check"} {
		refused(t, root, as(expired, action))
	}
	must(t, Apply(t.Context(), root, as(expired, "remove")))
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("expired credentials were not removed")
	}
	refused(t, root, request(t, time.Now()))
}
