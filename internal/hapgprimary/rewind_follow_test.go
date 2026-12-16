package hapgprimary

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestPrepareRewindFollower(t *testing.T) {
	for _, fault := range []string{"ok", "wrong-repair", "revoked", "wrong-preview", "foreign", "attached", "lost", "busy-after", "wrong-result"} {
		t.Run(fault, func(t *testing.T) {
			p, q, r, previous, leader, proof, snapshot := rewindFixture(t)
			source, pin := snapshot.Volume()
			preview, err := rewindOutput([]byte(dryOutput), previous, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			name := previous.Scope + "-rewind-repair-" + strings.Repeat("3", 32)
			repair := RewindRepair{preview, name, r.repairBinding(q, name, previous.Scope+"-data-b", pin)}
			switch fault {
			case "wrong-repair":
				repair.Binding = strings.Repeat("4", 64)
			case "revoked":
				proof.OldWriterIsolated = false
			case "wrong-preview":
				repair.Preview.CheckpointLSN = "0/11"
			}
			var dst, binding string
			staged := false
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				if input != nil {
					t.Fatal("unexpected input")
				}
				n := args[len(args)-1]
				switch args[0] {
				case "image":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "container":
					if args[1] != "ls" {
						t.Fatal("unexpected command")
					}
					if fault == "attached" && n == "volume="+name || fault == "busy-after" && staged && n == "volume="+dst {
						return []byte("busy"), nil
					}
					return nil, nil
				case "volume":
					if args[1] == "create" {
						if dst != "" || !strings.HasPrefix(n, previous.Scope+"-rewind-follow-") {
							t.Fatal("reused destination")
						}
						dst = n
						binding = strings.TrimPrefix(args[len(args)-2], RewindFollowerLabel+"=")
						if len(binding) != 64 {
							t.Fatal("missing pin")
						}
						return []byte(dst + "\n"), nil
					}
					if args[1] != "inspect" {
						t.Fatal("unexpected mutation")
					}
					labels := map[string]string{standbyOwner: standbyBinding(p)}
					switch n {
					case source:
						labels = map[string]string{RewindSnapshotLabel: pin}
					case name:
						if fault != "foreign" {
							labels = map[string]string{RewindRepairLabel: repair.Binding}
						}
					case dst:
						labels = map[string]string{RewindFollowerLabel: binding}
					}
					return json.Marshal(map[string]any{"Name": n, "Driver": "local", "Scope": "local", "Labels": labels})
				case "run":
					if slices.Contains(args, rewindProbe) {
						return []byte("Database system identifier: " + p.SystemID + "\nDatabase cluster state: shut down\nLatest checkpoint's TimeLineID: 1\nwal_log_hints setting: on\nData page checksum version: 1\n"), nil
					}
					if slices.Contains(args, rewindCheck) {
						return []byte(dryOutput), nil
					}
					if staged || dst == "" {
						t.Fatal("unexpected write")
					}
					staged = true
					for _, arg := range []string{"--network=none", "--read-only", prepareRewindCopy, stageRewindFollower, "type=volume,src=" + name + ",dst=/repair,volume-nocopy,readonly", "type=volume,src=" + dst + ",dst=/follower,volume-nocopy"} {
						if !slices.Contains(args, arg) {
							t.Fatal("missing isolation", arg)
						}
					}
					if fault == "lost" {
						return nil, context.DeadlineExceeded
					}
					if fault == "wrong-result" {
						return []byte("maybe"), nil
					}
					return []byte("prepared\n"), nil
				}
				t.Fatal("unexpected command")
				return nil, nil
			}
			receipt, retained, err := r.prepareRewindFollower(t.Context(), q, leader, &proof, snapshot, repair, run)
			if retained != dst {
				t.Fatal("wrong retained name")
			}
			switch fault {
			case "ok":
				if err != nil || !staged || receipt != (RewindFollower{repair, dst, binding}) {
					t.Fatal(err, receipt)
				}
				return
			case "lost", "busy-after", "wrong-result":
				if !staged {
					t.Fatal("missed fault")
				}
			default:
				if staged || dst != "" {
					t.Fatal("unsafe preparation")
				}
			}
			if err == nil || receipt != (RewindFollower{}) {
				t.Fatal("accepted invalid result")
			}
		})
	}
}
