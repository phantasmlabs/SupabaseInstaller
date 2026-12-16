package haworkspace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func request(t *testing.T, seat string) contracts.HAWorkspaceRequest {
	t.Helper()
	server := strings.Repeat("b", 32)
	r := contracts.HAWorkspaceRequest{
		ID: strings.Repeat("a", 32), ServerID: server, Scope: "sbi-ha-" + server,
		Seat: seat, NodeID: strings.ToLower(seat), Generation: 9, ManifestSHA256: strings.Repeat("c", 64),
		Replication: "strict_sync", MaxConnections: 64, Action: "prepare",
		Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 5432}, {NodeID: "b", WriterPort: 5432}, {NodeID: "c"}},
	}
	return rendered(t, r)
}

func rendered(t *testing.T, r contracts.HAWorkspaceRequest) contracts.HAWorkspaceRequest {
	t.Helper()
	files, err := r.Files()
	must(t, err)
	r.SHA256 = contracts.HAWorkspaceDigest(files)
	if !r.Valid() {
		t.Fatal("test request failed validation")
	}
	return r
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func action(r contracts.HAWorkspaceRequest, name string) contracts.HAWorkspaceRequest {
	r.Action = name
	return r
}

func location(root string, r contracts.HAWorkspaceRequest) string {
	return filepath.Join(root, ".ha-work-"+r.NodeID, r.ID)
}

func refuse(t *testing.T, root string, r contracts.HAWorkspaceRequest) {
	t.Helper()
	if err := Apply(t.Context(), root, r); err != errUnavailable {
		t.Fatal("request succeeded or returned an internal error")
	}
}

func TestPrepareVerifyRetryRemove(t *testing.T) {
	for _, seat := range []string{"A", "B", "C"} {
		t.Run(seat, func(t *testing.T) {
			root, r := t.TempDir(), request(t, seat)
			files, err := r.Files()
			must(t, err)
			dir := location(root, r)
			base := filepath.Dir(dir)
			must(t, Apply(t.Context(), root, action(r, "probe")))
			refuse(t, root, action(r, "check"))
			if _, err := os.Lstat(base); !os.IsNotExist(err) {
				t.Fatal("a read-only action created files")
			}
			must(t, Apply(t.Context(), root, r))
			names, err := os.ReadDir(dir)
			if err != nil || len(names) != len(files)+3 || (files["writer.json"] != nil) != (seat != "C") {
				t.Fatal("unexpected workspace entries")
			}
			before := map[string]os.FileInfo{}
			for _, path := range []string{dir, base, filepath.Join(dir, "pgdata"), filepath.Join(dir, "pgconfig"), filepath.Join(dir, "etcd")} {
				st, err := os.Lstat(path)
				if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
					t.Fatal("incorrect directory permissions")
				}
				before[path] = st
				if path != base && path != dir {
					if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
						t.Fatal("data directory is not empty")
					}
				}
			}
			for leaf, want := range files {
				path := filepath.Join(dir, leaf)
				st, err := os.Lstat(path)
				if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
					t.Fatal("incorrect configuration permissions")
				}
				before[path] = st
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
					t.Fatal("incorrect configuration")
				}
			}
			must(t, Apply(t.Context(), root, action(r, "check")))
			must(t, Apply(t.Context(), root, r))
			for path, st := range before {
				if after, err := os.Lstat(path); err != nil || !os.SameFile(st, after) {
					t.Fatal("retry replaced a workspace entry")
				}
			}
			for range 2 {
				must(t, Apply(t.Context(), root, action(r, "remove")))
			}
			entries, err := os.ReadDir(base)
			if err != nil || len(entries) != 1 || entries[0].Name() != r.ID+".removed" {
				t.Fatal("private cancellation marker must be the only remaining entry")
			}
			if st, err := entries[0].Info(); err != nil || st.Size() != 32 || st.Mode().Perm() != 0600 {
				t.Fatal("incorrect marker")
			}
			refuse(t, root, r)
			refuse(t, root, action(r, "check"))
		})
	}
}

func TestReassignmentAndParallelOperations(t *testing.T) {
	root, r := t.TempDir(), request(t, "A")
	must(t, Apply(t.Context(), root, r))
	for _, mutate := range []func(*contracts.HAWorkspaceRequest){
		func(r *contracts.HAWorkspaceRequest) { r.Generation++ },
		func(r *contracts.HAWorkspaceRequest) { r.ManifestSHA256 = strings.Repeat("f", 64) },
		func(r *contracts.HAWorkspaceRequest) {
			r.ServerID = strings.Repeat("e", 32)
			r.Scope = "sbi-ha-" + r.ServerID
		},
		func(r *contracts.HAWorkspaceRequest) { r.Replication = "async" },
		func(r *contracts.HAWorkspaceRequest) { r.MaxConnections++ },
		func(r *contracts.HAWorkspaceRequest) { r.Placements[1].WriterPort++ },
	} {
		changed := r
		mutate(&changed)
		changed = rendered(t, changed)
		for _, op := range []string{"prepare", "check", "remove"} {
			refuse(t, root, action(changed, op))
		}
		must(t, Apply(t.Context(), root, action(r, "check")))
	}
	other := r
	other.ID = strings.Repeat("d", 32)
	other = rendered(t, other)
	must(t, Apply(t.Context(), root, other))
	must(t, Apply(t.Context(), root, action(r, "remove")))
	must(t, Apply(t.Context(), root, action(other, "check")))
}

func TestRemoveOvertakesPrepare(t *testing.T) {
	root, r := t.TempDir(), request(t, "B")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			if i%3 == 0 {
				if err := Apply(t.Context(), root, action(r, "remove")); err != nil {
					t.Error("racing remove failed")
				}
			} else {
				_ = Apply(t.Context(), root, r)
			}
		})
	}
	wg.Wait()
	refuse(t, root, r)
	must(t, Apply(t.Context(), root, action(r, "remove")))
	entries, err := os.ReadDir(filepath.Dir(location(root, r)))
	if err != nil || len(entries) != 1 || entries[0].Name() != r.ID+".removed" {
		t.Fatal("delayed prepare survived removal")
	}
}

func TestCanceledWhileLocked(t *testing.T) {
	root, r := t.TempDir(), request(t, "C")
	base := filepath.Dir(location(root, r))
	must(t, os.Mkdir(base, 0700))
	f, err := os.Open(base)
	must(t, err)
	defer f.Close()
	must(t, unix.Flock(int(f.Fd()), unix.LOCK_EX))
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if Apply(ctx, root, r) != errUnavailable || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("canceled prepare did not wait for the workspace lock")
	}
	must(t, unix.Flock(int(f.Fd()), unix.LOCK_UN))
	if names, err := os.ReadDir(base); err != nil || len(names) != 0 {
		t.Fatal("canceled prepare published a workspace")
	}
	must(t, Apply(t.Context(), root, action(r, "remove")))
	refuse(t, root, r)
}
