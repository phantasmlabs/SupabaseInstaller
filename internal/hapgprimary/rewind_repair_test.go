package hapgprimary

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestRewindRepairCopy(t *testing.T) {
	for _, fault := range []string{"none", "no-op", "foreign", "busy", "attached-after", "revoked", "mismatch", "cancelled", "lost"} {
		t.Run(fault, func(t *testing.T) {
			p, q, r, previous, leader, proof, snapshot := rewindFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			source, pin := snapshot.Volume()
			old := previous.Scope + "-data-b"
			var dst, binding string
			repaired := false
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				if input != nil {
					t.Fatal("unexpected input")
				}
				n := args[len(args)-1]
				switch args[0] {
				case "image":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "volume":
					if args[1] == "create" {
						if dst != "" || !strings.HasPrefix(n, previous.Scope+"-rewind-repair-") {
							t.Fatal("not fresh")
						}
						dst = n
						binding = strings.TrimPrefix(args[len(args)-2], RewindRepairLabel+"=")
						if len(binding) != 64 {
							t.Fatal("invalid binding")
						}
						if fault == "revoked" {
							proof.OldWriterIsolated = false
						}
						return []byte(dst + "\n"), nil
					}
					if args[1] != "inspect" {
						t.Fatal("mutation")
					}
					labels := map[string]string{standbyOwner: standbyBinding(p)}
					if n == source {
						labels = map[string]string{RewindSnapshotLabel: pin}
					}
					if n == dst && fault != "foreign" {
						labels = map[string]string{RewindRepairLabel: binding}
					}
					return json.Marshal(map[string]any{"Name": n, "Driver": "local", "Scope": "local", "Labels": labels})
				case "container":
					if args[1] != "ls" {
						t.Fatal("unexpected mutation")
					}
					if n == "volume="+dst && (fault == "busy" || fault == "attached-after" && repaired) {
						return []byte("attached"), nil
					}
					return nil, nil
				case "run":
					if slices.Contains(args, rewindProbe) {
						return []byte("Database system identifier: " + p.SystemID + "\nDatabase cluster state: shut down\nLatest checkpoint's TimeLineID: 1\nwal_log_hints setting: on\nData page checksum version: 1\n"), nil
					}
					if slices.Contains(args, rewindCheck) {
						if fault == "no-op" {
							return []byte(strings.Split(dryOutput, "\n")[0] + "\npg_rewind: no rewind required\n"), nil
						}
						return []byte(dryOutput), nil
					}
					if repaired || dst == "" {
						t.Fatal("unexpected repair")
					}
					repaired = true
					for _, arg := range []string{"--read-only", "--network=none", "--pull=never", prepareRewindCopy, repairRewind,
						"type=volume,src=" + old + ",dst=/former,volume-nocopy,readonly",
						"type=volume,src=" + source + ",dst=/source,volume-nocopy,readonly",
						"type=volume,src=" + dst + ",dst=/repair,volume-nocopy"} {
						if !slices.Contains(args, arg) {
							t.Fatal("missing isolation", arg)
						}
					}
					switch fault {
					case "cancelled":
						cancel()
					case "lost":
						return nil, context.DeadlineExceeded
					case "mismatch":
						return []byte(strings.Replace(dryOutput, "1733570", "1733580", 1)), nil
					}
					return []byte(dryOutput), nil
				}
				t.Fatal("unexpected command")
				return nil, nil
			}
			result, name, err := r.repairRewindCopy(ctx, q, previous, leader, &proof, snapshot, run)
			if name != dst {
				t.Fatal("wrong retained volume")
			}
			if fault == "none" {
				if err != nil || !repaired || result.Volume != dst || result.Binding != binding || !result.Preview.RewindNeeded {
					t.Fatal(result, err)
				}
				return
			}
			if err == nil || result != (RewindRepair{}) {
				t.Fatal("unconfirmed repair")
			}
			switch fault {
			case "no-op":
				if dst != "" {
					t.Fatal("created unneeded copy")
				}
			case "foreign", "busy", "revoked":
				if repaired {
					t.Fatal("used unsafe destination")
				}
			default:
				if !repaired {
					t.Fatal("missed fault")
				}
			}
		})
	}
}
