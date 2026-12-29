package hapgprimary

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestRewindRejoin(t *testing.T) {
	for _, fault := range []string{"ok", "substitution", "stale", "wrong-label", "busy", "attached-after", "revoke-after", "lost", "replay-stuck", "reversed", "extra-output", "swap-ok", "swap-rollback", "swap-lost", "swap-rogue", "swap-attach", "swap-create", "swap-revoked", "swap-unknown", "swap-stale"} {
		t.Run(fault, func(t *testing.T) {
			p, q, r, previous, leader, proof, snapshot := rewindFixture(t)
			source, pin := snapshot.Volume()
			preview, err := rewindOutput([]byte(dryOutput), previous, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			repair := previous.Scope + "-rewind-repair-" + strings.Repeat("3", 32)
			bind := r.repairBinding(q, repair, previous.Scope+"-data-b", pin)
			dst := previous.Scope + "-rewind-follow-" + strings.Repeat("4", 32)
			f := RewindFollower{RewindRepair{preview, repair, bind}, dst, fmt.Sprintf("%x", sha256.Sum256([]byte(dst+"\x00"+bind)))}
			if fault == "substitution" {
				f.Volume = source
			}
			if fault == "stale" || fault == "swap-stale" {
				leader.started = leader.started.Add(-leaderLifetime)
			}
			swap := strings.HasPrefix(fault, "swap-")
			var volume, label string
			tried := false
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				if input != nil {
					t.Fatal("unexpected stdin")
				}
				n := args[len(args)-1]
				switch args[0] {
				case "image":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "volume":
					if swap && args[1] == "create" {
						if volume != "" || !strings.HasPrefix(n, previous.Scope+"-rewind-swap-") {
							t.Fatal("untrusted destination")
						}
						volume = n
						label = strings.TrimPrefix(args[len(args)-2], RewindSwapLabel+"=")
						if label != fmt.Sprintf("%x", sha256.Sum256([]byte(volume+"\x00"+f.Binding))) {
							t.Fatal("incorrect swap pin")
						}
						if fault == "swap-create" {
							return nil, context.DeadlineExceeded
						}
						return []byte(volume + "\n"), nil
					}
					if args[1] != "inspect" {
						t.Fatal("unexpected volume mutation")
					}
					labels := map[string]string{standbyOwner: standbyBinding(p)}
					switch n {
					case volume:
						if fault != "swap-rogue" {
							labels = map[string]string{RewindSwapLabel: label}
						}
					case source:
						labels = map[string]string{RewindSnapshotLabel: pin}
					case repair:
						labels = map[string]string{RewindRepairLabel: bind}
					case dst:
						if fault != "wrong-label" {
							labels = map[string]string{RewindFollowerLabel: f.Binding}
						}
					}
					return json.Marshal(map[string]any{"Name": n, "Scope": "local", "Driver": "local", "Labels": labels})
				case "container":
					if args[1] != "ls" {
						t.Fatal("container mutation")
					}
					if n == "volume="+volume && tried && fault == "swap-attach" {
						return []byte("attached"), nil
					}
					if n == "volume="+dst && (fault == "busy" || tried && fault == "attached-after") {
						return []byte("busy"), nil
					}
					return nil, nil
				case "run":
					if slices.Contains(args, rewindProbe) {
						return []byte("Database system identifier: " + p.SystemID + "\nDatabase cluster state: shut down\nLatest checkpoint's TimeLineID: 1\nwal_log_hints setting: on\nData page checksum version: 1\n"), nil
					}
					if slices.Contains(args, rewindCheck) {
						return []byte(dryOutput), nil
					}
					script, user := rejoinTrialScript, "postgres"
					if swap {
						script, user = rewindSwapScript, "0"
						if !slices.Contains(args, prepareRewindCopy) || !slices.Contains(args, "type=volume,src="+volume+",dst=/swap,volume-nocopy") || !slices.Contains(args, "type=volume,src="+previous.Scope+"-data-b,dst=/former,volume-nocopy,readonly") || strings.Count(strings.Join(args, " "), "type=volume,src=") != 5 {
							t.Fatal("wrong swap mounts")
						}
					}
					for _, arg := range []string{script, stageRewindFollower, "--network=none", "--read-only", "--cap-drop=ALL", user, "--pull=never", "type=volume,src=" + source + ",dst=/snapshot,volume-nocopy,readonly", "type=volume,src=" + repair + ",dst=/repair,volume-nocopy,readonly", "type=volume,src=" + dst + ",dst=/candidate,volume-nocopy,readonly"} {
						if !slices.Contains(args, arg) {
							t.Fatal("missing isolation", arg)
						}
					}
					if tried {
						t.Fatal("duplicate run")
					}
					tried = true
					switch fault {
					case "swap-rollback":
						return []byte("rolled-back\n"), nil
					case "swap-unknown":
						return []byte("rolled-back\ncommitted\n"), nil
					case "revoke-after", "swap-revoked":
						proof.OldWriterIsolated = false
					case "lost", "swap-lost":
						return nil, context.DeadlineExceeded
					case "replay-stuck":
						return []byte("0/10 0/10\n"), nil
					case "reversed":
						return []byte("1/0 0/FFFFFFFF\n"), nil
					case "extra-output":
						return []byte("0/10 0/20\nok\n"), nil
					}
					return []byte("0/FFFFFFFF 1/0\n"), nil
				}
				t.Fatal("unexpected command")
				return nil, nil
			}
			if swap {
				var result RewindSwap
				trial, err := r.runRejoin(t.Context(), q, leader, &proof, snapshot, f, run, &result)
				if result.Volume != volume || result.Binding != label {
					t.Fatal("lost volume reference")
				}
				switch fault {
				case "swap-ok":
					if err != nil || !tried || result.Selection != "follower" || result.Trial != trial || trial != (RejoinTrial{f, "0/FFFFFFFF", "1/0"}) {
						t.Fatal("swap not committed", err)
					}
				case "swap-rollback":
					if err != ErrRewindRolledBack || !tried || result.Selection != "former" || result.Trial != (RejoinTrial{}) {
						t.Fatal("rollback status", err)
					}
				default:
					if tried != (fault != "swap-rogue" && fault != "swap-create" && fault != "swap-stale") || err == nil || result.Selection != "" || trial != (RejoinTrial{}) {
						t.Fatal("did not quarantine", err)
					}
				}
				return
			}
			result, err := r.verifyRewindRejoin(t.Context(), q, leader, &proof, snapshot, f, run)
			if fault == "ok" {
				if !tried || err != nil || result != (RejoinTrial{f, "0/FFFFFFFF", "1/0"}) {
					t.Fatal(result, err)
				}
				return
			}
			switch fault {
			case "substitution", "stale", "wrong-label", "busy":
				if tried {
					t.Fatal("trial should have been blocked")
				}
			default:
				if !tried {
					t.Fatal("fault not exercised")
				}
			}
			if err == nil || result != (RejoinTrial{}) {
				t.Fatal("accepted invalid handoff")
			}
		})
	}
}
