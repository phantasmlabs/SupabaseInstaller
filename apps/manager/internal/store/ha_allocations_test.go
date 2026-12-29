package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
	"supabase-manager/internal/haconfig"
)

func allocationLease(offset int) contracts.HAReservation {
	r := exampleLease(offset)
	r.Report.Connections = contracts.HAConnections{Limit: r.Plan.Budget.MaxConnections, Headroom: 50}
	for _, svc := range r.Plan.Services {
		r.Report.Services = append(r.Report.Services, contracts.HAServiceCheck{
			Name: svc.Name, Planned: 3, Usable: 3, MinimumReady: svc.MinimumReady, Surge: svc.Surge,
		})
	}
	return r
}

func readyAllocation(t *testing.T, s *Store) (contracts.HAReservation, contracts.HAStage, contracts.HAAllocation) {
	t.Helper()
	enrollHASeats(t, s)
	return stageAllocation(t, s, allocationLease(0), 1)
}

func stageAllocation(t *testing.T, s *Store, r contracts.HAReservation, sequence int) (contracts.HAReservation, contracts.HAStage, contracts.HAAllocation) {
	t.Helper()
	ctx := t.Context()
	if err := s.ReserveHA(ctx, r); err != nil {
		t.Fatal(err)
	}
	stage := exampleStage(r, sequence)
	var placements [3]haconfig.Placement
	for i, seat := range r.Plan.Members {
		placements[i] = haconfig.Placement{NodeID: seat.NodeID, WriterPort: r.Plan.MemberPorts(i)["writer"]}
	}
	b := r.Plan.Budget
	for i, m := range stage.Members {
		req := contracts.HAStageRequest{
			Action: "stage", AttemptID: stage.ID, Replication: r.Plan.Replication, Placements: placements, MaxConnections: b.MaxConnections,
			Prepare: contracts.HAPrepareRequest{
				ReservationID: r.ID, ExpiresAt: r.ExpiresAt, Seat: m.Seat, NodeID: m.NodeID, Generation: 1,
				AgentSHA256: r.Report.Members[i].AgentSHA256, Ports: r.Plan.MemberPorts(i), Services: map[string]int{},
				FreeCores: b.FreeCores, FreeMemoryGiB: b.FreeMemoryGiB, FreeDiskGiB: b.FreeDiskGiB,
			},
		}
		for _, svc := range r.Plan.Services {
			req.Prepare.Services[svc.Name] = svc.Replicas[i]
		}
		raw, err := req.Artifact()
		if err != nil {
			t.Fatal(err)
		}
		stage.Members[i].SHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	if err := s.BeginHAStage(ctx, r, stage); err != nil {
		t.Fatal(err)
	}
	stage = moveStage(t, s, stage, "staging", "staged")
	stage = moveStage(t, s, stage, "staging", "verified")
	stage = moveStage(t, s, stage, "staged", "")
	a, err := habootstrap.NewAllocation(r, stage, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return r, stage, a
}

func TestHAAllocationSurvivesExpiryRestartAndCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "allocated.db")
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		r, stage, a := readyAllocation(t, s)
		leaseRead := WithHAReservation(ctx, r.ID)
		allocationRead := WithHAAllocation(ctx, r.ID)
		if used, err := s.PortInUseOnNode(allocationRead, "node-a", 8100); err != nil || !used {
			t.Fatal("allocation context ignored a lease")
		}
		if err := s.AllocateHA(ctx, r, stage, a); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.AllocateHA(ctx, r, stage, a))
		requireHAConflict(t, s.ReleaseHAAllocation(ctx, a.ID))
		if _, err := s.HAReservation(ctx, r.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("consumed lease visible")
		}
		if rows, err := s.ListHAReservations(ctx); err != nil || len(rows) != 0 {
			t.Fatal("listed consumed lease")
		}
		if err := s.ReleaseHAReservation(ctx, r.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("ordinary release reached allocation: %v", err)
		}
		if err := s.CheckHAReservation(ctx, r); !errors.Is(err, ErrNotFound) {
			t.Fatal("ordinary recheck reached allocation")
		}
		all, err := s.HAStages(ctx)
		if err != nil || len(all) != 1 || all[0].State != "discarding" || all[0].Members != stage.Members {
			t.Fatalf("missing durable cleanup: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(contracts.HAPrepareTTL + time.Second)
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if rows, err := s.HAAllocations(ctx); err != nil || len(rows) != 1 || rows[0].State != "allocated" || rows[0].ConfigSHA256 != a.ConfigSHA256 || rows[0].Members != stage.Members {
			t.Fatalf("allocation lost on restart: %v", err)
		}
		for _, m := range r.Plan.Members {
			if err := s.RecordNodeCapabilities(ctx, m.NodeID, 1, time.Now().UTC(), 2); err != nil {
				t.Fatal(err)
			}
		}
		requireHAConflict(t, s.CheckHAAllocation(ctx, a.ID, r.Report))
		fresh := allocationLease(0)
		if err := s.CheckHAAllocation(ctx, a.ID, fresh.Report); err != nil {
			t.Fatal(err)
		}
		// Exercise expiry sweeping and consume the remainder of all budgets.
		other := allocationLease(10)
		if err := s.ReserveHA(ctx, other); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckHAAllocation(ctx, a.ID, fresh.Report); err != nil {
			t.Fatal(err)
		}
		tight := allocationLease(0)
		tight.Report.Members[2].Resources.DiskUsedBytes++
		requireHAConflict(t, s.CheckHAAllocation(ctx, a.ID, tight.Report))
		requireHAConflict(t, s.ReserveHA(allocationRead, allocationLease(20)))
		for _, tc := range []struct {
			kind string
			port int
			used bool
		}{
			{"reservation", 8100, true}, {"allocation", 8100, false}, {"allocation", 8110, true}, {"wrong", 8100, true},
		} {
			probe := leaseRead
			if tc.kind == "allocation" {
				probe = allocationRead
			}
			if tc.kind == "wrong" {
				probe = WithHAAllocation(ctx, other.ID)
			}
			if used, err := s.PortInUseOnNode(probe, "node-a", tc.port); err != nil || used != tc.used {
				t.Fatalf("read exemption %s/%d: %v %v", tc.kind, tc.port, used, err)
			}
		}
		p, cfg := createNodeProject(t, s, "allocated", "node-b")
		bind := map[string]int{"API": 8100}
		if ok, err := s.TryReservePortsForDeployment(allocationRead, p.ID, p.Deployment, bind, time.Now()); err != nil || ok {
			t.Fatalf("allocation bypass: %v", err)
		}
		cfg.Network.APIPort = 8100
		if _, _, err := s.AdmitConfiguration(allocationRead, nodeAdmission(p, cfg)); !errors.Is(err, ErrConfigurationConflict) {
			t.Fatalf("configuration bypass: %v", err)
		}
		discarding, original, err := s.HAStage(ctx, a.StageID)
		if err != nil || original.ID != r.ID || !original.ExpiresAt.Equal(r.ExpiresAt) {
			t.Fatalf("lost original lease snapshot: %v", err)
		}
		partial := discarding
		partial.Members[0].State = "discarded"
		if err := s.UpdateHAStage(ctx, discarding, partial); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.ReleaseHAAllocation(ctx, a.ID))
		moveStage(t, s, partial, "discarded", "discarded")
		if err := s.CheckHAAllocation(ctx, a.ID, fresh.Report); err != nil {
			t.Fatal(err)
		}
		if err := s.ReleaseHAReservation(ctx, r.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("ordinary release bypassed cleaned allocation")
		}
		for range 2 {
			if err := s.ReleaseHAAllocation(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
		}
		if rows, err := s.HAAllocations(ctx); err != nil || len(rows) != 0 {
			t.Fatal("listed a tombstone")
		}
		dead, err := s.HAAllocation(ctx, a.ID)
		if err != nil || dead.State != "released" || dead.ConfigSHA256 != a.ConfigSHA256 {
			t.Fatalf("lost immutable tombstone: %v", err)
		}
		if err := s.CheckHAAllocation(ctx, a.ID, fresh.Report); !errors.Is(err, ErrNotFound) {
			t.Fatal("verified a released allocation")
		}
		if _, old, err := s.HAStage(ctx, stage.ID); err != nil || old.ID != r.ID {
			t.Fatal("lost cleanup evidence")
		}
		requireHAConflict(t, s.ReserveHA(ctx, fresh))
		requireHAConflict(t, s.AllocateHA(ctx, r, stage, a))
		fresh.ID = strings.Repeat("d", 32)
		if err := s.ReserveHA(ctx, fresh); err != nil {
			t.Fatalf("released resources not reusable: %v", err)
		}
		if err := s.ReleaseHAAllocation(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckHAReservation(ctx, fresh); err != nil {
			t.Fatalf("repeat release damaged replacement: %v", err)
		}
		if err := s.ReleaseHAReservation(ctx, fresh.ID); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.TryReservePortsForDeployment(ctx, p.ID, p.Deployment, bind, time.Now()); err != nil || !ok {
			t.Fatalf("standalone did not reuse port: %v", err)
		}
	})
}

func TestHAAllocationRechecksStageEvidenceAndActiveClaims(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	r, stage, a := readyAllocation(t, s)
	if _, err := s.HAAllocation(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("unallocated record exists")
	}
	if err := s.ReleaseHAAllocation(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing allocation released")
	}
	if err := s.CheckHAAllocation(ctx, a.ID, r.Report); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing allocation checked")
	}
	for _, mutate := range []func(*contracts.HAAllocation){
		func(x *contracts.HAAllocation) { x.Scope = "sbi-ha-unrelated" },
		func(x *contracts.HAAllocation) { x.ConfigSHA256 = strings.Repeat("a", 64) },
		func(x *contracts.HAAllocation) { x.Members[1].State = "staged" },
		func(x *contracts.HAAllocation) { x.Database.Members[0].DataVolume = "old" },
		func(x *contracts.HAAllocation) { x.State = "released" },
	} {
		bad := a
		mutate(&bad)
		requireHAConflict(t, s.AllocateHA(ctx, r, stage, bad))
	}
	changedStage := stage
	changedStage.UpdatedAt = stage.UpdatedAt.Add(time.Nanosecond)
	requireHAConflict(t, s.AllocateHA(ctx, r, changedStage, a))
	changedStage = stage
	changedStage.Members[0].SHA256 = strings.Repeat("f", 64)
	requireHAConflict(t, s.AllocateHA(ctx, r, changedStage, a))
	changed := r
	changed.Plan.SourceProjectID = "source"
	requireHAConflict(t, s.AllocateHA(ctx, changed, stage, a))
	changed = r
	changed.Report.CheckedAt = time.Now().Add(-time.Minute)
	requireHAConflict(t, s.AllocateHA(ctx, changed, stage, a))
	changed = r
	changed.Report = allocationLease(0).Report
	changed.Report.Members[1].Resources.CPUPercent = 90
	requireHAConflict(t, s.AllocateHA(ctx, changed, stage, a))
	// Even a valid digest generated for another plan may not be substituted.
	changed = r
	changed.Plan.Ingress.HTTPHost = "changed.example.com"
	altered, err := habootstrap.NewAllocation(changed, stage, a.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.AllocateHA(ctx, r, stage, altered))
	for _, generation := range []int{2, 1} {
		if _, err := s.DB().Exec("UPDATE managed_nodes SET generation=? WHERE id='node-a'", generation); err != nil {
			t.Fatal(err)
		}
		if generation == 2 {
			requireHAConflict(t, s.AllocateHA(ctx, r, stage, a))
		}
	}
	r.Report = allocationLease(0).Report
	if err := s.AllocateHA(ctx, r, stage, a); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*contracts.HAPreflightReport){
		func(x *contracts.HAPreflightReport) { x.Members[1].Generation++ },
		func(x *contracts.HAPreflightReport) { x.Members[0].FailureDomain = "other" },
		func(x *contracts.HAPreflightReport) {
			for i := range x.Members {
				x.Members[i].AgentSHA256 = strings.Repeat("c", 64)
			}
		},
		func(x *contracts.HAPreflightReport) { x.Members[1].FreePorts[0]++ },
		func(x *contracts.HAPreflightReport) {
			x.Members[0].Resources.MemoryUsedBytes = x.Members[0].Resources.MemoryTotalBytes
		},
		func(x *contracts.HAPreflightReport) { x.Members = x.Members[:2] },
		func(x *contracts.HAPreflightReport) {
			x.Issues = append(x.Issues, contracts.HAProblem{Code: "conflict"})
		},
	} {
		bad := allocationLease(0).Report
		mutate(&bad)
		requireHAConflict(t, s.CheckHAAllocation(ctx, a.ID, bad))
	}
	if err := s.CheckHAAllocation(ctx, a.ID, r.Report); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("DELETE FROM ha_reserved_ports WHERE node_id='node-b' AND port=8100"); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.CheckHAAllocation(ctx, a.ID, r.Report))
	if _, err := s.DB().Exec("INSERT INTO ha_reserved_ports(reservation_id,node_id,port) VALUES(?,'node-b',8100)", a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeNode(ctx, "node-c", 1, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.CheckHAAllocation(ctx, a.ID, r.Report))
	if rows, err := s.HAAllocations(ctx); err != nil || len(rows) != 1 {
		t.Fatal("failed recheck released resources")
	}
}

func TestHAAllocationAtomicRollbackAndPermanentIdentity(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	r, stage, a := readyAllocation(t, s)
	exec := func(sql string) {
		t.Helper()
		if _, err := s.DB().Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER interrupt_cleanup BEFORE UPDATE OF state ON ha_stages
 WHEN NEW.state='discarding' BEGIN SELECT RAISE(ABORT,'forced cleanup fault'); END`)
	if err := s.AllocateHA(ctx, r, stage, a); err == nil {
		t.Fatal("missing injection failure")
	}
	if _, err := s.HAAllocation(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("partial allocation visible")
	}
	if saved, _, err := s.HAStage(ctx, stage.ID); err != nil || saved != stage {
		t.Fatal("stage changed despite failure")
	}
	if err := s.CheckHAReservation(ctx, r); err != nil {
		t.Fatal("lease consumed despite rollback")
	}
	exec("DROP TRIGGER interrupt_cleanup")
	if err := s.AllocateHA(ctx, r, stage, a); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"DELETE FROM ha_reservations",
		"UPDATE ha_allocations SET snapshot_json='{}'",
		"UPDATE ha_allocations SET state='released',active_reservation_id=NULL",
		"DELETE FROM ha_allocations",
	} {
		if _, err := s.DB().Exec(sql); err == nil {
			t.Fatalf("integrity guard bypassed: %s", sql)
		}
	}
	disposing, _, err := s.HAStage(ctx, stage.ID)
	if err != nil {
		t.Fatal(err)
	}
	moveStage(t, s, disposing, "discarded", "discarded")
	exec(`CREATE TRIGGER interrupt_release BEFORE DELETE ON ha_reservations BEGIN SELECT RAISE(ABORT,'forced release fault'); END`)
	if err := s.ReleaseHAAllocation(ctx, a.ID); err == nil {
		t.Fatal("missing release failure")
	}
	if err := s.CheckHAAllocation(ctx, a.ID, r.Report); err != nil {
		t.Fatalf("partial release: %v", err)
	}
	exec("DROP TRIGGER interrupt_release")
	if err := s.ReleaseHAAllocation(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("DELETE FROM ha_allocations"); err == nil {
		t.Fatal("removed allocation tombstone")
	}
}

func TestHAAllocationAndCapacityCompetitionAcrossConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	r, stage, a := readyAllocation(t, s)
	ctx := WithHAAllocation(t.Context(), a.ID)
	race := func(f func(*Store, int) error) {
		t.Helper()
		start := make(chan struct{})
		done := make(chan error, 2)
		for i, db := range []*Store{s, other} {
			go func() { <-start; done <- f(db, i) }()
		}
		close(start)
		first, second := <-done, <-done
		if !(first == nil && errors.Is(second, ErrHAConflict) || second == nil && errors.Is(first, ErrHAConflict)) {
			t.Fatalf("expected one winner: %v %v", first, second)
		}
	}
	race(func(db *Store, _ int) error { return db.AllocateHA(ctx, r, stage, a) })
	// Both applicants would fit individually. Together they would exceed
	// each node's free budget, despite having disjoint listener ports.
	race(func(db *Store, i int) error { return db.ReserveHA(ctx, allocationLease(10+i*10)) })
	if leases, err := s.ListHAReservations(ctx); err != nil || len(leases) != 1 {
		t.Fatalf("unexpected leases: %d %v", len(leases), err)
	}
	if err := s.CheckHAAllocation(ctx, a.ID, r.Report); err != nil {
		t.Fatalf("winning claims lost: %v", err)
	}
}

func TestHAAllocationCannotConsumeExpiredStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := openTestStore(t)
		r, stage, a := readyAllocation(t, s)
		time.Sleep(contracts.HAPrepareTTL)
		r.Report = allocationLease(0).Report
		if err := s.AllocateHA(ctx, r, stage, a); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired stage consumed: %v", err)
		}
		if _, err := s.HAAllocation(ctx, a.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("allocation persisted after expiry")
		}
		if saved, _, err := s.HAStage(ctx, stage.ID); err != nil || saved != stage {
			t.Fatal("expired stage changed")
		}
	})
}

func TestHAAllocationUpgradeRetainsExistingLeasesAndStagedFiles(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r, stage, a := readyAllocation(t, s)
	// Migration 026 is additive. Remove just its objects from this isolated
	// database to exercise opening a 025 store with a live staged lease.
	if _, err = s.DB().Exec(dropDCS + `DROP TABLE ha_workspaces;
 DROP TABLE ha_trusts;
 DROP TABLE ha_servers;
 DROP VIEW ha_claims;
 DROP TABLE ha_allocations;
 DELETE FROM schema_migrations WHERE version IN (26,27,28,29)`); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.CheckHAReservation(ctx, r); err != nil {
		t.Fatalf("lost pre-upgrade claims: %v", err)
	}
	if saved, _, err := s.HAStage(ctx, stage.ID); err != nil || saved != stage {
		t.Fatal("lost pre-upgrade stage")
	}
	if err = s.AllocateHA(ctx, r, stage, a); err != nil {
		t.Fatalf("upgrade blocked allocation: %v", err)
	}
}

func TestHAAllocationCorruptSnapshotDoesNotReleaseClaims(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	r, stage, a := readyAllocation(t, s)
	if err := s.AllocateHA(ctx, r, stage, a); err != nil {
		t.Fatal(err)
	}
	cleanup, _, err := s.HAStage(ctx, stage.ID)
	if err != nil {
		t.Fatal(err)
	}
	moveStage(t, s, cleanup, "discarded", "discarded")
	if _, err := s.DB().Exec(`DROP TRIGGER ha_allocation_identity_immutable;
 UPDATE ha_allocations SET snapshot_json=json_set(snapshot_json,'$.database.members[0].dataVolume','untrusted')`); err != nil {
		t.Fatal(err)
	}
	_, err = s.HAAllocation(ctx, a.ID)
	requireHAConflict(t, err)
	_, err = s.HAAllocations(ctx)
	requireHAConflict(t, err)
	requireHAConflict(t, s.CheckHAAllocation(ctx, a.ID, r.Report))
	requireHAConflict(t, s.ReleaseHAAllocation(ctx, a.ID))
	if used, err := s.PortInUseOnNode(ctx, "node-c", 8103); err != nil || !used {
		t.Fatal("corruption allowed port reuse")
	}
}
