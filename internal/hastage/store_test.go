package hastage

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func request(t *testing.T) contracts.HAStageRequest {
	t.Helper()
	r := contracts.HAStageRequest{
		AttemptID: strings.Repeat("a", 32), Action: "stage", Replication: "strict_sync", MaxConnections: 300,
		Placements: [3]haconfig.Placement{{NodeID: "node-a", WriterPort: 8200}, {NodeID: "node-b"}, {NodeID: "node-c", WriterPort: 8200}},
		Prepare: contracts.HAPrepareRequest{
			ReservationID: strings.Repeat("b", 32), NodeID: "node-a", Generation: 7, Seat: "A",
			AgentSHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
			Ports: map[string]int{"writer": 8200}, FreeCores: 2, FreeMemoryGiB: 4, FreeDiskGiB: 50,
			Services: map[string]int{"gateway": 1, "postgrest": 1, "auth": 1, "storage": 1, "functions": 1, "supavisor": 1},
		},
	}
	return signed(t, r)
}

func signed(t *testing.T, r contracts.HAStageRequest) contracts.HAStageRequest {
	t.Helper()
	body, err := r.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	r.SHA256 = fmt.Sprintf("%x", sha256.Sum256(body))
	return r
}

func location(root string, r contracts.HAStageRequest) string {
	return filepath.Join(root, ".ha-stage-"+r.Prepare.NodeID, r.Prepare.ReservationID+"-"+r.AttemptID+".json")
}

func TestStageAtomicRetryCheckAndIsolatedDiscard(t *testing.T) {
	root := t.TempDir()
	r := request(t)
	file := location(root, r)
	r.Action = "probe"
	if err := Apply(t.Context(), root, r); err != nil {
		t.Fatal(err)
	}
	r.Action = "check"
	if err := Apply(t.Context(), root, r); err == nil {
		t.Fatal("missing stage passed readback")
	}
	if _, err := os.Lstat(filepath.Dir(file)); !os.IsNotExist(err) {
		t.Fatal("probe or check wrote a directory")
	}
	r.Action = "stage"
	if err := Apply(t.Context(), root, r); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private stage missing: %v", err)
	}
	want, _ := r.Artifact()
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("stage differs: %v", err)
	}
	for _, action := range []string{"stage", "check"} {
		r.Action = action
		if err := Apply(t.Context(), root, r); err != nil {
			t.Fatal(err)
		}
	}
	if again, err := os.Lstat(file); err != nil || !os.SameFile(info, again) {
		t.Fatal("retry replaced immutable stage")
	}
	conflict := r
	conflict.MaxConnections++
	conflict = signed(t, conflict)
	for _, action := range []string{"stage", "check", "discard"} {
		conflict.Action = action
		if err := Apply(t.Context(), root, conflict); err == nil {
			t.Fatalf("%s accepted mismatched content", action)
		}
	}
	second := r
	second.AttemptID = strings.Repeat("c", 32)
	second.Action = "stage"
	second = signed(t, second)
	if err := Apply(t.Context(), root, second); err != nil {
		t.Fatal(err)
	}
	r.Action = "discard"
	for range 2 {
		if err := Apply(t.Context(), root, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("discard left the artifact")
	}
	r.Action = "stage"
	if err := Apply(t.Context(), root, r); err == nil {
		t.Fatal("late stage recreated a discarded file")
	}
	second.Action = "check"
	if err := Apply(t.Context(), root, second); err != nil {
		t.Fatalf("discard damaged unrelated attempt: %v", err)
	}
}

func TestStageRejectsUntrustedPathsAndCorruption(t *testing.T) {
	for _, attack := range []string{"root symlink", "directory symlink", "stage symlink", "marker symlink", "hard link", "corrupt"} {
		t.Run(attack, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			r := request(t)
			path := location(root, r)
			data, _ := r.Artifact()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			shared := filepath.Join(outside, "sensitive")
			must(os.WriteFile(shared, data, 0600))
			switch attack {
			case "root symlink":
				root = filepath.Join(root, "link")
				must(os.Symlink(outside, root))
			case "directory symlink":
				must(os.Symlink(outside, filepath.Dir(path)))
			default:
				must(os.Mkdir(filepath.Dir(path), 0700))
				switch attack {
				case "stage symlink":
					must(os.Symlink(shared, path))
				case "marker symlink":
					must(os.Symlink(shared, strings.TrimSuffix(path, ".json")+".discarded"))
				case "hard link":
					must(os.Link(shared, path))
				case "corrupt":
					must(os.WriteFile(path, []byte("tampered"), 0600))
				}
			}
			for _, action := range []string{"stage", "check", "discard"} {
				r.Action = action
				if err := Apply(t.Context(), root, r); err == nil {
					t.Errorf("%s followed unsafe path", action)
				}
			}
			if got, err := os.ReadFile(shared); err != nil || !bytes.Equal(data, got) {
				t.Fatal("modified outside file")
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
				t.Fatal("wrote outside private directory")
			}
		})
	}
}

func TestStageDiscardOvertakesWriters(t *testing.T) {
	root, r := t.TempDir(), request(t)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			attempt := r
			if i%3 == 0 {
				attempt.Action = "discard"
			}
			err := Apply(t.Context(), root, attempt)
			if attempt.Action == "discard" && err != nil {
				t.Errorf("discard: %v", err)
			}
		})
	}
	wg.Wait()
	if err := Apply(t.Context(), root, r); err == nil {
		t.Fatal("late stage accepted")
	}
	entries, err := os.ReadDir(filepath.Dir(location(root, r)))
	if err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), ".discarded") {
		t.Fatalf("expected only a cancellation marker: %v %v", entries, err)
	}
}

func TestStageDiscardAfterExpiryOrRendererUpgrade(t *testing.T) {
	root, r := t.TempDir(), request(t)
	r.Prepare.ExpiresAt = time.Now().UTC().Add(-time.Minute)
	old, _ := r.Artifact()
	old = bytes.Replace(old, []byte("48MB"), []byte("32MB"), 1)
	r.SHA256 = fmt.Sprintf("%x", sha256.Sum256(old))
	path := location(root, r)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"probe", "stage", "check"} {
		r.Action = action
		if err := Apply(t.Context(), root, r); err == nil {
			t.Fatalf("expired attempt %s accepted", action)
		}
	}
	r.Action = "discard"
	wrong := r
	wrong.Prepare.Generation++
	if err := Apply(t.Context(), root, wrong); err == nil {
		t.Fatal("another generation could remove the stage")
	}
	if err := Apply(t.Context(), root, r); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("old stage retained")
	}
}

func TestStageReapsOnlyExpiredCancellationRecords(t *testing.T) {
	root, r := t.TempDir(), request(t)
	dir := filepath.Dir(location(root, r))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	expired := r
	expired.Prepare.ExpiresAt = time.Now().UTC().Add(-time.Minute)
	var keep []string
	var expiredPath string
	for i, kind := range []string{"expired", "active", "foreign", "non-canonical", "wrong name", "public", "interrupted", "symlink"} {
		cur := expired
		cur.AttemptID = fmt.Sprintf("%032x", i+1)
		name := strings.TrimSuffix(location(root, cur), ".json") + ".discarded"
		mode := os.FileMode(0600)
		if kind != "expired" {
			keep = append(keep, name)
		}
		switch kind {
		case "expired":
			expiredPath = name
		case "active":
			cur.Prepare.ExpiresAt = r.Prepare.ExpiresAt
		case "foreign":
			cur.Prepare.NodeID = "other"
		case "wrong name":
			cur.AttemptID = strings.Repeat("f", 32)
		case "public":
			mode = 0644
		case "interrupted":
			if err := os.WriteFile(location(root, cur), []byte("retain"), 0600); err != nil {
				t.Fatal(err)
			}
		case "symlink":
			if err := os.Symlink(expiredPath, name); err != nil {
				t.Fatal(err)
			}
			continue
		}
		data := cancellationProof(cur)
		if kind == "non-canonical" {
			data = append(data, '\n')
		}
		if err := os.WriteFile(name, data, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := Apply(t.Context(), root, r); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(expiredPath); !os.IsNotExist(err) {
		t.Fatalf("expired cancellation was retained: %v", err)
	}
	for _, path := range keep {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("removed an unrelated or active file: %v", err)
		}
	}
}
