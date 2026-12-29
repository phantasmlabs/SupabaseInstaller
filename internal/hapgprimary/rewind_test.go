package hapgprimary

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestInspectOldPrimary(t *testing.T) {
	for _, seat := range []string{"A", "B", "C"} {
		t.Run(seat, func(t *testing.T) {
			p := standbyRequest(t, seat)
			r := Runner{Image: "sha256:" + strings.Repeat("d", 64), SeedImage: "sha256:" + strings.Repeat("f", 64)}
			leader := "A"
			if seat == "A" {
				leader = "B"
			}
			q := contracts.HASwitchRequest{ID: strings.Repeat("8", 32), Epoch: time.Now().UnixNano(), PrimaryID: p.PrimaryID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: p.DCS, Leader: leader, Target: leader, Action: "inspect"}
			w := q.DCS.Workspace
			previous := LeaderTerm{Seat: seat, Scope: w.Scope, SystemID: q.SystemID, Revision: 10, Lease: 11, Cluster: 2, Timeline: 1}
			current := LeaderTerm{Seat: leader, Scope: w.Scope, SystemID: q.SystemID, Revision: 12, Lease: 13, Cluster: 2, Timeline: 2}
			o := LeaderObservation{term: current, started: time.Now(), strict: true}
			proof := HandoffEvidence{Previous: previous, Current: current, OldWriterIsolated: true, ReplayTimeline: 1, Synchronous: true, ReplayLSN: 10, FlushLSN: 10}
			label, binding := standbyOwner, standbyBinding(p)
			if seat == "A" {
				label = "io.supabase-manager.ha.seed"
				binding = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{"seed-v1", r.SeedImage, q.SeedID, w.ID, w.SHA256, w.Scope, w.NodeID, w.ManifestSHA256}, "\x00"))))
			} else {
				q.StandbyID = p.ID
			}
			control := "Database system identifier: " + q.SystemID + "\nDatabase cluster state: shut down\nLatest checkpoint's TimeLineID: 1\nwal_log_hints setting: on\nData page checksum version: 0\n"
			fault := ""
			runs := 0
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				if input != nil {
					t.Fatal("credentials delivered")
				}
				switch args[0] {
				case "image":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "volume":
					if args[1] != "inspect" {
						t.Fatal(args)
					}
					value := binding
					if fault == "foreign" {
						value = "bad"
					}
					return json.Marshal(map[string]any{"Name": args[len(args)-1], "Driver": "local", "Scope": "local", "Labels": map[string]string{label: value}})
				case "container":
					if args[1] != "ls" {
						t.Fatal(args)
					}
					if fault == "busy" {
						return []byte("other"), nil
					}
					return nil, nil
				case "run":
					runs++
					for _, want := range []string{"--network=none", "--read-only", "--pull=never", rewindProbe, binding, q.SystemID} {
						if !slices.Contains(args, want) {
							t.Fatal("missing", want)
						}
					}
					if strings.Count(strings.Join(args, " "), "volume-nocopy,readonly") != 2 {
						t.Fatal("unguarded mounts")
					}
					return []byte(control), nil
				default:
					t.Fatal(args)
				}
				return nil, nil
			}
			inspect := func() (RewindReport, error) { return r.inspectOldPrimary(t.Context(), q, previous, run) }
			d, err := inspect()
			if err != nil || !d.WALHints() || d.Checksums() || d.AllowDryRun(o, &proof) != nil {
				t.Fatal("blocked valid target", err)
			}
			if d.AllowDryRun(o, nil) != ErrOldWriter {
				t.Fatal("missing fence accepted")
			}
			stale := d
			stale.started = stale.started.Add(-leaderLifetime)
			if stale.AllowDryRun(o, &proof) != ErrRewindTarget {
				t.Fatal("accepted stale volume check")
			}
			for _, fault = range []string{"busy", "foreign"} {
				if _, err = inspect(); err == nil || runs != 1 {
					t.Fatal("mounted unverified target", fault)
				}
			}
			fault = ""
			base := control
			for _, bad := range []string{strings.Replace(base, "shut down", "shut down in recovery", 1), strings.Replace(base, "TimeLineID: 1", "TimeLineID: 2", 1), strings.Replace(base, q.SystemID, "12", 1), base + "wal_log_hints setting: off\n", ""} {
				control = bad
				if _, err = inspect(); err == nil {
					t.Fatal("accepted inconsistent control")
				}
			}
			control = strings.Replace(base, "setting: on", "setting: off", 1)
			d, err = inspect()
			if err != nil || d.AllowDryRun(o, &proof) != ErrRewindPrerequisite {
				t.Fatal("missing hints ignored")
			}
			control = strings.Replace(control, "version: 0", "version: 1", 1)
			d, err = inspect()
			if err != nil || !d.Checksums() || d.AllowDryRun(o, &proof) != nil {
				t.Fatal("checksum branch")
			}
		})
	}
}
