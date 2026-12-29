package hapgprimary

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPasswordRotationPhases(t *testing.T) {
	for _, tc := range []string{"success", "preflight", "term", "committed", "lost", "retry", "replica-old"} {
		t.Run(tc, func(t *testing.T) {
			cfg := passwordConfig{Leader: "B"}
			var mu sync.Mutex
			calls := map[string]int{}
			run := func(ctx context.Context, seat, phase, term, system, manifest, previous, desired string) (passwordProbe, error) {
				mu.Lock()
				defer mu.Unlock()
				calls[phase]++
				if phase == "commit" && (seat != "B" || calls["inspect"] != 3) {
					t.Error("commit did not follow all probes")
				}
				if phase != "inspect" && term != "1:2" {
					t.Error("missing pinned term")
				}
				result := passwordProbe{Term: "1:2", Changed: phase != "inspect" || tc == "retry"}
				if tc == "preflight" && seat == "C" && phase == "inspect" || tc == "committed" && phase == "commit" || tc == "lost" && phase == "reload" && seat == "A" {
					return passwordProbe{}, errors.New("secret")
				}
				if tc == "term" && seat == "A" {
					result.Term = "1:3"
				}
				if tc == "replica-old" && phase == "verify" && seat == "A" {
					result.Changed = false
				}
				return result, nil
			}
			err := cfg.rotate(context.Background(), "123", "manifest", "old", "new", run)
			if (err == nil) != (tc == "success" || tc == "retry") || (err != nil && err != errPassword) {
				t.Fatal(err)
			}
			if (tc == "preflight" || tc == "term") && calls["commit"] != 0 {
				t.Error("committed after invalid probes")
			}
			if err == nil && (calls["verify"] != 3 || calls["reload"] != 3 || calls["commit"] != 1) {
				t.Fatal(calls)
			}
		})
	}
}

func TestPasswordConfigIdentity(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "request")
	key := filepath.Join(dir, "identity")
	if err := os.WriteFile(key, []byte("dummy"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := passwordConfig{Scope: "sbi-ha-" + strings.Repeat("a", 32), Cluster: "123", Leader: "C", Seats: map[string]passwordSeat{}}
	for _, seat := range []string{"A", "B", "C"} {
		id := strings.Repeat(strings.ToLower(seat), 64)
		cfg.Seats[seat] = passwordSeat{ID: id, Image: "sha256:" + id, Label: id, Identity: key, KnownHosts: key, Peer: "user@node-" + seat}
	}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePasswordConfig(path, cfg.Scope); err != nil {
		t.Fatal(err)
	}
	if ValidatePasswordConfig(path, cfg.Scope+"b") == nil {
		t.Fatal("wrong scope accepted")
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if ValidatePasswordConfig(path, cfg.Scope) == nil {
		t.Fatal("readable identity accepted")
	}
}

func TestPasswordMemberScript(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	if out, err := exec.Command(python, "-I", "-B", "testdata/password.py").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
