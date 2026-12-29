package hapgprimary

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestRewindCapture(t *testing.T) {
	for _, fault := range []string{"none", "invalid", "image-volume", "foreign", "busy", "lost-create", "wrong-destination", "failed-copy", "cancelled", "reattached", "term-drift"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := Runner{Image: "sha256:" + strings.Repeat("a", 64)}
			stage := RewindStage{Leader: LeaderTerm{Scope: "sbi-ha-" + strings.Repeat("1", 32), SystemID: "7530000000000000000", Seat: "B", Timeline: 2, Lease: 12, Cluster: 10, Revision: 11}, ID: strings.Repeat("4", 32), ControlSHA256: strings.Repeat("b", 64)}
			src, pin := stage.Volume()
			if src == "" {
				t.Fatal("invalid fixture")
			}
			if fault == "invalid" {
				stage.ID = "../data"
			}
			if fault == "term-drift" {
				stage.Leader.Lease++
			}
			var dst, binding string
			copied := false
			run := func(_ context.Context, in []byte, args ...string) ([]byte, error) {
				if fault == "invalid" || in != nil {
					t.Fatal("unexpected call or stdin")
				}
				switch args[0] {
				case "image":
					if fault == "image-volume" {
						return json.Marshal(map[string]any{"ID": r.Image, "Config": map[string]any{"Volumes": map[string]any{"/pgdata": nil}}})
					}
					return json.Marshal(map[string]string{"ID": r.Image})
				case "volume":
					name := args[len(args)-1]
					switch args[1] {
					case "create":
						if dst != "" || name == src || !strings.HasPrefix(name, stage.Leader.Scope+"-rewind-") {
							t.Fatal("unexpected creation")
						}
						dst = name
						binding = strings.TrimPrefix(args[len(args)-2], RewindSnapshotLabel+"=")
						if fault == "lost-create" {
							return nil, context.DeadlineExceeded
						}
						return []byte(dst + "\n"), nil
					case "inspect":
						labels := map[string]string{RewindStageLabel: pin}
						if name == dst {
							labels = map[string]string{RewindSnapshotLabel: binding}
						} else if name != src {
							t.Fatal("unexpected source")
						}
						if fault == "foreign" || fault == "wrong-destination" && name == dst {
							labels = nil
						}
						return json.Marshal(map[string]any{"Name": name, "Labels": labels, "Scope": "local", "Driver": "local"})
					}
				case "container":
					if args[1] != "ls" {
						t.Fatal("mutated container")
					}
					if fault == "busy" || fault == "reattached" && copied {
						return []byte("in-use"), nil
					}
					return nil, nil
				case "run":
					if copied || dst == "" {
						t.Fatal("copy without fresh destination")
					}
					copied = true
					for _, want := range []string{"--network=none", "--read-only", "--pull=never", "--cap-drop=ALL", "type=volume,src=" + src + ",dst=/stage,volume-nocopy,readonly", "type=volume,src=" + dst + ",dst=/snapshot,volume-nocopy", captureRewind, r.Image, stage.Leader.SystemID, stage.ControlSHA256} {
						if !slices.Contains(args, want) {
							t.Fatal("missing check", want)
						}
					}
					if fault == "cancelled" {
						cancel()
					}
					if fault == "failed-copy" {
						return nil, nil
					}
					return []byte(stage.ControlSHA256 + "\n"), nil
				}
				t.Fatal("unexpected command", args)
				return nil, nil
			}
			receipt, name, err := r.captureRewindSnapshot(ctx, stage, run)
			if name != dst {
				t.Fatal("lost destination identity")
			}
			if fault == "none" {
				n, b := receipt.Volume()
				if err != nil || !copied || n != dst || b != binding || receipt.Leader != stage.Leader || receipt.ControlSHA256 != stage.ControlSHA256 {
					t.Fatal("unusable dry-run receipt", receipt, err)
				}
				return
			}
			if err == nil || receipt != (RewindSnapshot{}) {
				t.Fatal("published invalid snapshot")
			}
			if fault != "reattached" && fault != "failed-copy" && fault != "cancelled" && copied {
				t.Fatal("mounted before validation")
			}
		})
	}
}
