//go:build integration

package hapgprimary

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Uses the pinned ARM64 HA lab dependencies in an isolated Docker network.
// All persistent objects are scoped to an ephemeral run ID.
func TestLocalPatroniElectionDocker(t *testing.T) {
	if os.Getenv("HA_LOCAL_PATRONI_LIVE") != "1" {
		t.Skip("set HA_LOCAL_PATRONI_LIVE=1 to start the disposable offline HA lab")
	}
	cache := os.Getenv("HA_LAB_CACHE")
	if !filepath.IsAbs(cache) {
		t.Fatal("HA_LAB_CACHE must be an absolute path to the pinned lab packages")
	}
	for _, policy := range []string{"strict_sync", "async"} {
		t.Run(policy, func(t *testing.T) {
			cmd := exec.Command("python3", "-B", "testdata/promotion_local_live.py", cache, policy)
			cmd.Env = append(os.Environ(), "HA_REPLACEMENT_PROBE="+replacementProbe)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			} else {
				t.Log(string(out))
			}
		})
	}
}
