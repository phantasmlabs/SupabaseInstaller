package hapgprimary

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the exact pre-publication shell guard against isolated directories.
// Use a controlled pg_controldata response instead of starting PostgreSQL.
func TestStandbyGuard(t *testing.T) {
	for _, tc := range []struct {
		name, mode, change string
		complete, want     bool
	}{
		{"initial", "standby_clone", "", false, true},
		{"unknown", "bootstrap", "", false, false},
		{"both wiped", "rejoin", "", false, false},
		{"prior claim", "standby_clone", "", true, false},
		{"hidden residue", "standby_clone", "hidden", false, false},
		{"unexpected filename", "standby_clone", "newline", false, false},
		{"existing", "rejoin", "", true, true},
		{"old primary", "rejoin", "primary", true, false},
		{"running", "rejoin", "pid", true, false},
		{"restore", "rejoin", "restore", true, false},
		{"stale marker", "rejoin", "pending", true, false},
		{"interrupted", "rejoin", "partial", true, false},
		{"missing key", "rejoin", "missing", true, false},
		{"linked signal", "rejoin", "link", true, false},
		{"dangling restore", "rejoin", "dangling", true, false},
		{"bad pg version", "rejoin", "old", true, false},
		{"control failed", "rejoin", "failed", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, config := t.TempDir(), t.TempDir()
			write := func(dir, name, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.complete {
				if err := os.Mkdir(filepath.Join(data, "global"), 0700); err != nil {
					t.Fatal(err)
				}
				write(data, "global/pg_control", "control")
				write(data, "PG_VERSION", "17\n")
				if tc.change != "link" {
					write(data, "standby.signal", "")
				}
				if tc.change != "partial" {
					write(config, ".ha-standby", "proof")
				}
				if tc.change != "missing" {
					write(config, "pgsodium_root.key", "key")
				}
			}
			switch tc.change {
			case "hidden":
				write(config, ".ha-standby.pending", "proof")
			case "newline":
				write(data, "\n", "data")
			case "pid":
				write(data, "postmaster.pid", "1234")
			case "restore":
				write(data, "recovery.signal", "")
			case "pending":
				write(config, ".ha-standby.pending", "proof")
			case "link", "dangling":
				src, dst := "PG_VERSION", "standby.signal"
				if tc.change == "dangling" {
					src, dst = "missing", "recovery.signal"
				}
				if err := os.Symlink(src, filepath.Join(data, dst)); err != nil {
					t.Fatal(err)
				}
			case "old":
				write(data, "PG_VERSION", "16")
			}
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-euc", `set -o pipefail
pg_controldata(){
 if test "$change" = primary; then
   echo "Database cluster state: shut down"
 else
   echo "Database cluster state: shut down in recovery"
 fi
 test "$change" != failed
}
`+standbyGuard+`
IFS= read -r next
test "$next" = payload`)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "PGDATA=" + data, "config=" + config, "change=" + tc.change}
			cmd.Stdin = strings.NewReader(tc.mode + "\npayload\n")
			if msg, err := cmd.CombinedOutput(); (err == nil) != tc.want {
				t.Fatalf("guard %s: %v %s", tc.mode, err, msg)
			}
		})
	}
}
