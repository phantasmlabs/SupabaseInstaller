package hatruststore

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
)

func request(t *testing.T, at time.Time) contracts.HATrustRequest {
	t.Helper()
	at = at.UTC().Truncate(time.Second)
	server := strings.Repeat("b", 32)
	r := contracts.HATrustRequest{
		ID: strings.Repeat("a", 32), ServerID: server, ManifestSHA256: strings.Repeat("c", 64), Scope: "sbi-ha-" + server,
		Seat: "B", NodeID: "node-b", Generation: 9, Action: "install", ExpiresAt: at.Add(23*time.Hour + 55*time.Minute),
	}
	b, err := hapki.Issue(r.Scope, at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Clear)
	r.Files = maps.Clone(b.Members[1].Etcd)
	maps.Copy(r.Files, b.Members[1].Patroni)
	r.SHA256 = contracts.HATrustDigest(r.Files)
	return r
}

func as(r contracts.HATrustRequest, action string) contracts.HATrustRequest {
	r.Action = action
	if action != "install" {
		r.Files = nil
	}
	return r
}

func location(root string, r contracts.HATrustRequest) string {
	return filepath.Join(root, ".ha-trust-"+r.NodeID, r.ID)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func refused(t *testing.T, root string, r contracts.HATrustRequest) {
	t.Helper()
	if err := Apply(t.Context(), root, r); err != errUnavailable {
		t.Fatal("unsafe request succeeded or leaked an implementation error")
	}
}

func TestInstallCheckRetryAndRemove(t *testing.T) {
	root, r := t.TempDir(), request(t, time.Now())
	dir := location(root, r)
	must(t, Apply(t.Context(), root, as(r, "probe")))
	refused(t, root, as(r, "check"))
	if _, err := os.Lstat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Fatal("read-only request wrote a directory")
	}
	must(t, Apply(t.Context(), root, r))
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != len(contracts.HATrustFiles) {
		t.Fatal("incomplete credential set")
	}
	for _, path := range []string{dir, filepath.Dir(dir)} {
		if st, err := os.Lstat(path); err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
			t.Fatal("unsafe directory permissions")
		}
	}
	for _, file := range files {
		st, err := file.Info()
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
			t.Fatal("unsafe credential permissions")
		}
		data, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil || !bytes.Equal(data, r.Files[file.Name()]) {
			t.Fatal("unexpected credential file")
		}
	}
	key := filepath.Join(dir, "client.key")
	before, err := os.Stat(key)
	must(t, err)
	must(t, Apply(t.Context(), root, as(r, "check")))
	must(t, Apply(t.Context(), root, r))
	if after, err := os.Stat(key); err != nil || !os.SameFile(before, after) {
		t.Fatal("install retry replaced a key")
	}
	other := r
	other.ID = strings.Repeat("d", 32)
	must(t, Apply(t.Context(), root, other))
	for range 2 {
		must(t, Apply(t.Context(), root, as(r, "remove")))
	}
	for _, name := range []string{dir, dir + ".binding"} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Fatal("operation files remained after removal")
		}
	}
	if st, err := os.Lstat(dir + ".removed"); err != nil || st.Mode().Perm() != 0600 || st.Size() != 32 {
		t.Fatal("missing private cancellation record")
	}
	refused(t, root, r)
	refused(t, root, as(r, "check"))
	must(t, Apply(t.Context(), root, as(other, "check")))
}

func TestBindingsCannotBeReassigned(t *testing.T) {
	root, r := t.TempDir(), request(t, time.Now())
	must(t, Apply(t.Context(), root, r))
	refused(t, root, request(t, time.Now()))
	for _, change := range []func(*contracts.HATrustRequest){
		func(r *contracts.HATrustRequest) { r.Generation++ },
		func(r *contracts.HATrustRequest) { r.Seat = "C" },
		func(r *contracts.HATrustRequest) {
			r.ServerID = strings.Repeat("e", 32)
			r.Scope = "sbi-ha-" + r.ServerID
		},
		func(r *contracts.HATrustRequest) { r.ManifestSHA256 = strings.Repeat("f", 64) },
		func(r *contracts.HATrustRequest) { r.SHA256 = strings.Repeat("d", 64) },
		func(r *contracts.HATrustRequest) { r.ExpiresAt = r.ExpiresAt.Add(-time.Minute) },
	} {
		changed := r
		change(&changed)
		for _, action := range []string{"install", "check", "remove"} {
			refused(t, root, as(changed, action))
		}
		must(t, Apply(t.Context(), root, as(r, "check")))
	}
	other := r
	other.NodeID = "node-c"
	refused(t, root, as(other, "check"))
	must(t, Apply(t.Context(), root, as(other, "remove")))
	must(t, Apply(t.Context(), root, as(r, "check")))
}

func TestConcurrentRemoveOvertakesInstall(t *testing.T) {
	root, r := t.TempDir(), request(t, time.Now())
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			if i%3 == 0 {
				if err := Apply(t.Context(), root, as(r, "remove")); err != nil {
					t.Error("concurrent removal failed")
				}
			} else {
				_ = Apply(t.Context(), root, r)
			}
		})
	}
	wg.Wait()
	refused(t, root, r)
	must(t, Apply(t.Context(), root, as(r, "remove")))
	entries, err := os.ReadDir(filepath.Dir(location(root, r)))
	if err != nil || len(entries) != 1 || entries[0].Name() != r.ID+".removed" {
		t.Fatal("credentials or partial state survived cancellation")
	}
}

func TestCancellationWhileLockedCannotPublish(t *testing.T) {
	root, r := t.TempDir(), request(t, time.Now())
	base := filepath.Dir(location(root, r))
	must(t, os.Mkdir(base, 0700))
	f, err := os.Open(base)
	must(t, err)
	defer f.Close()
	must(t, unix.Flock(int(f.Fd()), unix.LOCK_EX))
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Millisecond)
	defer cancel()
	if Apply(ctx, root, r) != errUnavailable || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("cancelled install acquired a blocked lock")
	}
	must(t, unix.Flock(int(f.Fd()), unix.LOCK_UN))
	must(t, Apply(t.Context(), root, as(r, "remove")))
	refused(t, root, r)
}
