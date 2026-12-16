package hapgprimary

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCleanStandbyHandoff(t *testing.T) {
	for _, fault := range []string{"ok", "revoked", "changed", "foreign", "lost", "plain", "lag", "writable", "wrong-volume", "lost-stop", "stale-after", "old-started", "cancel"} {
		t.Run(fault, func(t *testing.T) {
			p, q, r, old, leader, proof, snapshot := rewindFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			source, pin := snapshot.Volume()
			var dst, binding string
			started, stopped := false, false
			count := 0
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				n := args[len(args)-1]
				switch args[0] {
				case "image":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "container":
					if fault == "old-started" && started && n == "volume="+old.Scope+"-data-b" {
						return []byte("old"), nil
					}
					return nil, nil
				case "volume":
					if args[1] == "create" {
						if dst != "" || !strings.HasPrefix(n, old.Scope+"-rewind-handoff-") {
							t.Fatal(n)
						}
						dst = n
						binding = strings.TrimPrefix(args[len(args)-2], RewindHandoffLabel+"=")
						if len(binding) != 64 {
							t.Fatal("bad volume binding")
						}
						return []byte(dst + "\n"), nil
					}
					labels := map[string]string{standbyOwner: standbyBinding(p)}
					if n == source {
						labels = map[string]string{RewindSnapshotLabel: pin}
					}
					if n == dst && fault != "foreign" {
						labels = map[string]string{RewindHandoffLabel: binding}
					}
					return json.Marshal(map[string]any{"Name": n, "Driver": "local", "Scope": "local", "Labels": labels})
				case "run":
					if slices.Contains(args, rewindProbe) {
						return []byte("Database system identifier: " + p.SystemID + "\nDatabase cluster state: shut down\nLatest checkpoint's TimeLineID: 1\nwal_log_hints setting: on\nData page checksum version: 1\n"), nil
					}
					if !slices.Contains(args, rewindCheck) {
						for _, v := range []string{"--network=none", "type=volume,src=" + old.Scope + "-data-b,dst=/former,volume-nocopy,readonly", "type=volume,src=" + source + ",dst=/source,volume-nocopy,readonly", "type=volume,src=" + dst + ",dst=/repair,volume-nocopy", repairRewind + cleanFollowerSettings("C", "B", q.DCS.Workspace.MaxConnections)} {
							if !slices.Contains(args, v) {
								t.Fatal("bad copy", v)
							}
						}
					}
					return []byte(dryOutput), nil
				}
				t.Fatal("unknown command")
				return nil, nil
			}
			rt := RejoinRuntime{
				Observe: func(context.Context) (LeaderObservation, HandoffEvidence, error) {
					count++
					leader.started = time.Now()
					leader.strict = q.DCS.Workspace.Replication == "strict_sync"
					if fault == "revoked" && count == 2 {
						proof.OldWriterIsolated = false
					}
					if fault == "changed" && count == 2 {
						leader.term.Revision++
					}
					if fault == "stale-after" && count == 3 {
						leader.started = leader.started.Add(-leaderLifetime)
					}
					return leader, proof, nil
				},
				Start: func(_ context.Context, n CleanStandby) error {
					if n.Volume != dst || n.Binding != binding || n.Seat != "B" || n.Leader != snapshot.Leader {
						t.Fatal("incorrect pin")
					}
					started = true
					if fault == "lost" || fault == "lost-stop" {
						return context.DeadlineExceeded
					}
					if fault == "cancel" {
						cancel()
					}
					return nil
				},
				Inspect: func(_ context.Context, n CleanStandby) (StandbyStatus, error) {
					v := StandbyStatus{Standby: n, ReadOnly: true, Streaming: true, InRecovery: true, TLS: true, Flush: 40, Replay: 40}
					switch fault {
					case "lag":
						v.Replay--
					case "plain":
						v.TLS = false
					case "writable":
						v.ReadOnly = false
					case "wrong-volume":
						v.Standby.Volume = "trial"
					}
					return v, nil
				},
				Stop: func(c context.Context, _ CleanStandby) error {
					if c.Err() != nil {
						t.Fatal("cleanup cancelled")
					}
					stopped = true
					if fault == "lost-stop" {
						return context.DeadlineExceeded
					}
					return nil
				},
			}
			status, retained, err := r.rejoinCleanStandby(ctx, q, old, snapshot, rt, run)
			if retained == "" || retained != dst {
				t.Fatal("lost destination", retained, err)
			}
			if fault == "ok" {
				if err != nil || !started || stopped || count != 3 || status.Standby.Volume != dst {
					t.Fatal(status, err, count)
				}
				return
			}
			if err == nil || status != (StandbyStatus{}) || started != stopped {
				t.Fatal("unsafe acceptance", err, started, stopped)
			}
			if (fault == "lost-stop") != errors.Is(err, ErrRewindQuarantine) {
				t.Fatal(err)
			}
			if (fault == "revoked" || fault == "changed" || fault == "foreign") == started {
				t.Fatal("wrong phase", fault)
			}
		})
	}
}
