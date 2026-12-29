package hapgprimary

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

const dryOutput = "pg_rewind: servers diverged at WAL location 0/1733570 on timeline 1\npg_rewind: rewinding from last common checkpoint at 0/17334F8 on timeline 1\npg_rewind: Done!\n"

func rewindFixture(t *testing.T) (contracts.HAStandbyRequest, contracts.HASwitchRequest, Runner, LeaderTerm, LeaderObservation, HandoffEvidence, RewindSnapshot) {
	t.Helper()
	p := standbyRequest(t, "B")
	q := contracts.HASwitchRequest{ID: strings.Repeat("8", 32), Epoch: time.Now().UnixNano(), PrimaryID: p.PrimaryID, SeedID: p.SeedID, StandbyID: p.ID, SystemID: p.SystemID, DCS: p.DCS, Leader: "C", Target: "C", Action: "inspect"}
	r := Runner{Image: "sha256:" + strings.Repeat("d", 64)}
	previous := LeaderTerm{Scope: p.DCS.Workspace.Scope, Seat: "B", SystemID: p.SystemID, Revision: 12, Lease: 13, Timeline: 1, Cluster: 123}
	current := LeaderTerm{Scope: previous.Scope, Seat: "C", SystemID: p.SystemID, Revision: 14, Lease: 15, Timeline: 2, Cluster: 123}
	leader := LeaderObservation{term: current, strict: true, started: time.Now()}
	proof := HandoffEvidence{Previous: previous, Current: current, OldWriterIsolated: true, Synchronous: true, ReplayTimeline: 1, ReplayLSN: 15, FlushLSN: 15}
	snapshot := RewindSnapshot{Leader: current, ID: strings.Repeat("a", 32), ControlSHA256: strings.Repeat("f", 64)}
	return p, q, r, previous, leader, proof, snapshot
}

func TestRewindDryRun(t *testing.T) {
	p, q, r, previous, leader, proof, snapshot := rewindFixture(t)
	current := leader.term
	name, pin := snapshot.Volume()
	if name == "" || pin == "" {
		t.Fatal("missing volume identity")
	}
	for _, fault := range []string{"none", "busy", "foreign", "detached", "stale", "fence", "bad-log", "late", "cancelled", "invalid-id"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			o, s, h := leader, snapshot, proof
			if fault == "detached" {
				s.Leader.Lease++
			}
			if fault == "stale" {
				o.started = o.started.Add(-leaderLifetime)
			}
			if fault == "fence" {
				h.OldWriterIsolated = false
			}
			if fault == "invalid-id" {
				s.ID = "foreign,dst=/etc"
			}
			calls, dry := 0, 0
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				calls++
				if input != nil {
					t.Fatal("unexpected stdin")
				}
				switch args[0] {
				case "image":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "volume":
					if args[1] != "inspect" {
						t.Fatal("volume mutation")
					}
					n := args[len(args)-1]
					labels := map[string]string{standbyOwner: standbyBinding(p)}
					if n == name && fault != "foreign" {
						labels = map[string]string{RewindSnapshotLabel: pin}
					}
					return json.Marshal(map[string]any{"Name": n, "Driver": "local", "Scope": "local", "Labels": labels})
				case "container":
					if args[1] != "ls" {
						t.Fatal("container mutation")
					}
					if fault == "busy" && args[len(args)-1] == "volume="+name {
						return []byte("used"), nil
					}
					return nil, nil
				case "run":
					if slices.Contains(args, rewindProbe) {
						return []byte("Database system identifier: " + p.SystemID + "\nDatabase cluster state: shut down\nLatest checkpoint's TimeLineID: 1\nwal_log_hints setting: on\nData page checksum version: 1\n"), nil
					}
					dry++
					for _, arg := range []string{"--read-only", "--cap-drop=ALL", "--network=none", "--pull=never", "postgres", rewindCheck, snapshot.ControlSHA256, "type=volume,src=" + name + ",dst=/rewind-source,volume-nocopy,readonly", "type=volume,src=" + previous.Scope + "-data-b,dst=/var/lib/postgresql/data,volume-nocopy,readonly"} {
						if !slices.Contains(args, arg) {
							t.Fatal("missing isolation", arg)
						}
					}
					if fault == "bad-log" {
						return []byte("foreign output"), nil
					}
					if fault == "cancelled" {
						cancel()
					}
					if fault == "late" {
						h.OldWriterIsolated = false
					}
					return []byte(dryOutput), nil
				default:
					t.Fatal("unexpected command")
				}
				return nil, nil
			}
			result, err := r.dryRunRewind(ctx, q, previous, o, &h, s, run)
			if fault == "none" {
				if err != nil || dry != 1 || result.Leader != current || !result.RewindNeeded || result.DivergenceLSN != "0/1733570" || result.CheckpointLSN != "0/17334F8" {
					t.Fatal(result, err)
				}
				return
			}
			if err == nil || result != (RewindPreview{}) {
				t.Fatal("published unverified preview")
			}
			switch fault {
			case "busy", "foreign":
				if dry != 0 {
					t.Fatal("used unsafe source")
				}
			case "invalid-id", "stale", "fence", "detached":
				if calls != 0 {
					t.Fatal("read without authority")
				}
			}
		})
	}
}

func TestRewindOutput(t *testing.T) {
	previous := LeaderTerm{Timeline: 1}
	unchanged := strings.Split(dryOutput, "\n")[0] + "\npg_rewind: no rewind required\n"
	if got, err := rewindOutput([]byte(unchanged), previous, RewindSnapshot{}); err != nil || got.RewindNeeded || got.CheckpointLSN != "" || got.DivergenceLSN != "0/1733570" {
		t.Fatal("misclassified no-op", got, err)
	}
	for _, bad := range []string{"", dryOutput + "unexpected\n", strings.ReplaceAll(dryOutput, "timeline 1", "timeline 2"), strings.Replace(dryOutput, "Done!", "aborted", 1)} {
		if _, err := rewindOutput([]byte(bad), previous, RewindSnapshot{}); err == nil {
			t.Fatal("accepted invalid output")
		}
	}
}
