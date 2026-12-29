package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

func enrollHASeats(t *testing.T, s *Store) {
	t.Helper()
	now := time.Now().UTC()
	for i := range 3 {
		n, digest, cert, cred := testNode(t, fmt.Sprintf("node-%c", 'a'+i), fmt.Sprintf("10.1.%d.2:9443", i))
		n.FailureDomain = fmt.Sprintf("zone-%c", 'a'+i)
		n.ExpiresAt = now.Add(time.Minute)
		if _, err := s.InviteNode(t.Context(), n, digest, now); err != nil {
			t.Fatal(err)
		}
		if err := s.EnrollNode(t.Context(), n.ID, 1, digest, cert, cred, now); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordNodeCapabilities(t.Context(), n.ID, 1, now, 2); err != nil {
			t.Fatal(err)
		}
	}
}

func exampleLease(offset int) contracts.HAReservation {
	now := time.Now().UTC()
	first := 8100 + offset
	p := contracts.HAPreflightPlan{Mode: contracts.DeploymentModeHA, Replication: "async", Storage: "shared",
		Ingress: contracts.HAIngress{HTTPHost: "api.example.com", SQLHost: "sql.example.com", WriterHost: "writer.example.com", TLS: "external",
			Applications: "writer", Management: "writer", Session: "writer", Transaction: "writer", Direct: "disabled",
			HTTPPort: first, SessionPort: first + 1, TransactionPort: first + 2, WriterPort: first + 3},
		Budget: contracts.HABudget{MaxConnections: 250, PoolerInternal: 5, PoolerClients: 100, ExternalClients: 50, Realtime: 5, OtherDirect: 5, Operations: 10, Reconnect: 10, FreeCores: 2, FreeMemoryGiB: 4, FreeDiskGiB: 50}}
	for _, name := range []string{"gateway", "postgrest", "auth", "storage", "functions", "supavisor"} {
		row := contracts.HAServicePlan{Name: name, Replicas: [3]int{1, 1, 1}, MinimumReady: 2, Path: "direct", Pool: 5, Surge: 1}
		if name == "gateway" {
			row.Path = "none"
			row.Pool = 0
		}
		p.Services = append(p.Services, row)
	}
	a := contracts.HAPreflightReport{CheckedAt: now, ReleaseBlockers: []contracts.HAProblem{{Code: "role_fencing"}}, Issues: []contracts.HAProblem{{Code: "recovery_missing"}}}
	for i := range p.Members {
		id := fmt.Sprintf("node-%c", 'a'+i)
		p.Members[i] = contracts.HASeat{NodeID: id, Generation: 1, HTTP: true, SQL: true, Writer: true}
		a.Members = append(a.Members, contracts.HAMemberCheck{HAInventoryNode: contracts.HAInventoryNode{ID: id, Generation: 1, FailureDomain: fmt.Sprintf("zone-%c", 'a'+i),
			Online: true, State: "active", LastSeen: now, CapabilityVersion: 2, Capabilities: nodeidentity.Capabilities(2)},
			AgentSHA256: strings.Repeat("b", 64), FreePorts: []int{first, first + 1, first + 2, first + 3}, Usable: true,
			Resources: &contracts.HostResources{CPUCores: 8, CPUPercent: 50, MemoryTotalBytes: 16 << 30, MemoryUsedBytes: 8 << 30, DiskTotalBytes: 200 << 30, DiskUsedBytes: 100 << 30, CollectedAt: now}})
	}
	return contracts.HAReservation{ID: fmt.Sprintf("%032x", offset+1), Plan: p, Report: a, CreatedAt: now, ExpiresAt: now.Add(contracts.HAPrepareTTL)}
}

func requireHAConflict(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrHAConflict) {
		t.Fatalf("wanted HA conflict, got %v", err)
	}
}
func expireLease(t *testing.T, s *Store, id string) {
	t.Helper()
	expired := time.Now().Add(-time.Second)
	if _, err := s.DB().Exec("UPDATE ha_reservations SET created_at_ns=?,expires_at_ns=? WHERE id=?", expired.Add(-contracts.HAPrepareTTL).UnixNano(), expired.UnixNano(), id); err != nil {
		t.Fatal(err)
	}
}

func TestHAReservationRestartSelfExclusionAndRelease(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ha.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	enrollHASeats(t, s)
	r := exampleLease(0)
	if err = s.ReserveHA(ctx, r); err != nil {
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
	all, err := s.ListHAReservations(ctx)
	if err != nil || len(all) != 1 || all[0].ID != r.ID || !all[0].ExpiresAt.Equal(r.ExpiresAt) {
		t.Fatalf("lost lease %v %v", all, err)
	}
	saved, err := s.HAReservation(ctx, r.ID)
	if err != nil || !saved.CreatedAt.Equal(r.CreatedAt) || saved.Report.Members[2].AgentSHA256 != r.Report.Members[2].AgentSHA256 {
		t.Fatal("lost evidence")
	}
	if err = s.CheckHAReservation(ctx, saved); err != nil {
		t.Fatal(err)
	}
	other := exampleLease(0)
	other.ID = strings.Repeat("a", 32)
	requireHAConflict(t, s.ReserveHA(WithHAReservation(ctx, r.ID), other))
	sameID := exampleLease(10)
	sameID.ID = r.ID
	requireHAConflict(t, s.ReserveHA(ctx, sameID))
	ignore := WithHAReservation(ctx, r.ID)
	for _, m := range r.Plan.Members {
		for port := 8100; port < 8104; port++ {
			if used, err := s.PortInUseOnNode(ctx, m.NodeID, port); err != nil || !used {
				t.Fatalf("missing %s port %d", m.NodeID, port)
			}
			if used, err := s.PortInUseOnNode(ignore, m.NodeID, port); err != nil || used {
				t.Fatalf("self-blocked: %v", err)
			}
			if used, err := s.PortInUseOnNode(WithHAReservation(ctx, other.ID), m.NodeID, port); err != nil || !used {
				t.Fatal("different lease ignored")
			}
		}
	}
	p, cfg := createNodeProject(t, s, "alpha", "node-b")
	bind := map[string]int{"API": 8102, "STUDIO": 8200}
	if ok, err := s.TryReservePortsForDeployment(ignore, p.ID, p.Deployment, bind, time.Now().Add(time.Hour)); err != nil || ok {
		t.Fatalf("write ignored the lease: %v %v", ok, err)
	}
	if used, err := s.PortInUseOnNode(ctx, "node-b", 8200); err != nil || used {
		t.Fatal("partial standalone reservation")
	}
	cfg.Network.APIPort = 8102
	input := nodeAdmission(p, cfg)
	input.Now = time.Now().Add(time.Hour)
	if _, _, err := s.AdmitConfiguration(ignore, input); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("pending config ignored lease: %v", err)
	}
	local, _ := createNodeProject(t, s, "localproj", "local")
	if ok, err := s.TryReservePorts(ctx, local.ID, bind, nodeTime); err != nil || !ok {
		t.Fatalf("blocked unrelated host: %v", err)
	}
	if err := s.ReleaseHAReservation(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseHAReservation(ctx, r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.CheckHAReservation(ctx, saved); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.HAReservation(ctx, r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if ok, err := s.TryReservePortsForDeployment(ctx, p.ID, p.Deployment, bind, nodeTime); err != nil || !ok {
		t.Fatalf("released port stayed reserved: %v", err)
	}
}

func TestHAReservationConflictsWithCommittedAndPendingPorts(t *testing.T) {
	for _, pending := range []bool{true, false} {
		s := openTestStore(t)
		enrollHASeats(t, s)
		p, cfg := createNodeProject(t, s, "alpha", "node-c")
		if pending {
			cfg.Network.APIPort = 8103
			if _, _, err := s.AdmitConfiguration(t.Context(), nodeAdmission(p, cfg)); err != nil {
				t.Fatal(err)
			}
		} else if ok, err := s.TryReservePortsForDeployment(t.Context(), p.ID, p.Deployment, map[string]int{"STUDIO": 8103}, nodeTime); err != nil || !ok {
			t.Fatal(err)
		}
		requireHAConflict(t, s.ReserveHA(t.Context(), exampleLease(0)))
		if used, err := s.PortInUseOnNode(t.Context(), "node-a", 8100); err != nil || used {
			t.Fatal("partial lease after conflict")
		}
	}
}

func TestHAReservationSharedCapacityAndExpiry(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	enrollHASeats(t, s)
	first := exampleLease(0)
	if err := s.ReserveHA(ctx, first); err != nil {
		t.Fatal(err)
	}
	for _, lower := range []func(*contracts.HostResources){
		func(h *contracts.HostResources) { h.CPUPercent += 0.1 }, func(h *contracts.HostResources) { h.DiskUsedBytes++ },
		func(h *contracts.HostResources) { h.MemoryUsedBytes++ }, func(h *contracts.HostResources) { h.CollectedAt = h.CollectedAt.Add(-time.Minute) },
	} {
		tight := exampleLease(10)
		lower(tight.Report.Members[2].Resources)
		requireHAConflict(t, s.ReserveHA(ctx, tight))
	}
	second := exampleLease(10)
	if err := s.ReserveHA(ctx, second); err != nil {
		t.Fatalf("exact headroom rejected: %v", err)
	}
	if err := s.CheckHAReservation(ctx, first); err != nil {
		t.Fatalf("deducted own capacity twice: %v", err)
	}
	first.Report.Members[1].Resources.MemoryUsedBytes++
	requireHAConflict(t, s.CheckHAReservation(ctx, first))
	requireHAConflict(t, s.ReserveHA(ctx, exampleLease(20)))
	expireLease(t, s, second.ID)
	if used, err := s.PortInUseOnNode(ctx, "node-b", 8110); err != nil || used {
		t.Fatal("expired port still claimed")
	}
	if _, err := s.HAReservation(ctx, second.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired lease visible")
	}
	if err := s.ReleaseHAReservation(ctx, second.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired lease released as active")
	}
	if err := s.CheckHAReservation(ctx, second); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired lease renewed")
	}
	if list, err := s.ListHAReservations(ctx); err != nil || len(list) != 1 || list[0].ID != first.ID {
		t.Fatal("listed expired lease")
	}
	if err := s.CheckHAReservation(ctx, first); err != nil {
		t.Fatal("expired capacity still charged")
	}
	if err := s.ReserveHA(ctx, exampleLease(10)); err != nil {
		t.Fatalf("expired plan prevented a new claim: %v", err)
	}
}

func TestHAInvalidEvidenceAndInFlightTargetChanges(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	enrollHASeats(t, s)
	for _, mutate := range []func(*contracts.HAReservation){
		func(r *contracts.HAReservation) { r.ID = "malformed" }, func(r *contracts.HAReservation) { r.ExpiresAt = r.ExpiresAt.Add(time.Minute) },
		func(r *contracts.HAReservation) { r.Plan.Mode = "standalone" }, func(r *contracts.HAReservation) { r.Report.DeploymentAllowed = true },
		func(r *contracts.HAReservation) {
			r.Report.Issues = append(r.Report.Issues, contracts.HAProblem{Code: "cpu"})
		},
		func(r *contracts.HAReservation) { r.Report.Members[0].Usable = false }, func(r *contracts.HAReservation) { r.Report.Members[0].Generation++ },
		func(r *contracts.HAReservation) { r.Plan.Members[1].NodeID = "local" }, func(r *contracts.HAReservation) { r.Plan.SourceProjectID = "missing" },
		func(r *contracts.HAReservation) { r.Report.Members[2].FreePorts[1] = 8142 }, func(r *contracts.HAReservation) { r.Report.CheckedAt = time.Now().Add(-time.Hour) },
		func(r *contracts.HAReservation) { r.Plan.Budget.FreeDiskGiB = 0 }, func(r *contracts.HAReservation) { r.Plan.Ingress.TLS = "managed" },
	} {
		r := exampleLease(0)
		mutate(&r)
		requireHAConflict(t, s.ReserveHA(ctx, r))
	}
	r := exampleLease(0)
	if err := s.ReserveHA(ctx, r); err != nil {
		t.Fatal(err)
	}
	changed, _ := s.HAReservation(ctx, r.ID)
	changed.Plan.Replication = "strict_sync"
	requireHAConflict(t, s.CheckHAReservation(ctx, changed))
	changed, _ = s.HAReservation(ctx, r.ID)
	for i := range changed.Report.Members {
		changed.Report.Members[i].AgentSHA256 = strings.Repeat("f", 64)
	}
	requireHAConflict(t, s.CheckHAReservation(ctx, changed))
	for _, sql := range []string{
		"UPDATE managed_nodes SET generation=2 WHERE id='node-a'",
		"UPDATE managed_nodes SET failure_domain='other' WHERE id='node-a'",
		"UPDATE managed_nodes SET last_seen_ns=1 WHERE id='node-a'",
		"UPDATE managed_nodes SET capability_version=1 WHERE id='node-a'",
		"DELETE FROM ha_reserved_ports WHERE node_id='node-a' AND port=8100",
		"DELETE FROM ha_reserved_nodes WHERE node_id='node-a'",
	} {
		if _, err := s.DB().Exec(sql); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.CheckHAReservation(ctx, r))
		if err := s.ReleaseHAReservation(ctx, r.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec("UPDATE managed_nodes SET generation=1,failure_domain='zone-a',last_seen_ns=?,capability_version=2 WHERE id='node-a'", time.Now().UnixNano()); err != nil {
			t.Fatal(err)
		}
		if err := s.ReserveHA(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevokeNode(ctx, "node-b", 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.CheckHAReservation(ctx, r))
}

func TestHAReservationRacesStandaloneAdmissionAcrossConnections(t *testing.T) {
	for _, candidate := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "ha.db")
		a, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		b, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		enrollHASeats(t, a)
		p, cfg := createNodeProject(t, a, "alpha", "node-a")
		cfg.Network.APIPort = 8100
		r := exampleLease(0)
		start := make(chan struct{})
		ha := make(chan error, 1)
		single := make(chan error, 1)
		ctx := t.Context()
		go func() {
			<-start
			ha <- a.ReserveHA(ctx, r)
		}()
		go func() {
			<-start
			if candidate {
				_, _, err := b.AdmitConfiguration(ctx, nodeAdmission(p, cfg))
				single <- err
			} else {
				accepted, err := b.TryReservePortsForDeployment(ctx, p.ID, p.Deployment, map[string]int{"API": 8100}, nodeTime)
				if !accepted && err == nil {
					err = ErrConfigurationConflict
				}
				single <- err
			}
		}()
		close(start)
		e1, e2 := <-ha, <-single
		if !(e1 == nil && errors.Is(e2, ErrConfigurationConflict) || e2 == nil && errors.Is(e1, ErrHAConflict)) {
			t.Fatalf("concurrent admission HA=%v standalone=%v", e1, e2)
		}
		if used, err := a.PortInUseOnNode(ctx, "node-a", 8100); err != nil || !used {
			t.Fatal("lost winning claim")
		}
	}
}

func TestHAReservationAtomicFailureLeavesNoClaims(t *testing.T) {
	s := openTestStore(t)
	enrollHASeats(t, s)
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_ha_port BEFORE INSERT ON ha_reserved_ports
 WHEN NEW.node_id='node-c' BEGIN SELECT RAISE(ABORT,'test rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveHA(t.Context(), exampleLease(0)); err == nil {
		t.Fatal("missing forced claim failure")
	}
	var total int
	if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM ha_reservations)+(SELECT count(*) FROM ha_reserved_nodes)+(SELECT count(*) FROM ha_reserved_ports)`).Scan(&total); err != nil || total != 0 {
		t.Fatal("partial claims persisted")
	}
}

func TestHAReservationRechecksPublishedLocalSourceAndRevision(t *testing.T) {
	testHAReservationRecovery(t, false)
}
func TestHAReservationRechecksRemoteRecoveryPoint(t *testing.T) {
	testHAReservationRecovery(t, true)
}
func testHAReservationRecovery(t *testing.T, remote bool) {
	ctx := t.Context()
	s := openTestStore(t)
	enrollHASeats(t, s)
	p := projectFixture()
	p.Status = contracts.ProjectStatusRunning
	if err := s.CreateProject(ctx, p, configurationFixture()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	op := contracts.Operation{ID: "local-point", ProjectID: p.ID, Type: contracts.OperationBackup, Status: contracts.OperationQueued, CreatedAt: now}
	if remote {
		if _, err := s.DB().Exec("UPDATE project_deployments SET node_id='node-a' WHERE project_id=?", p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AdmitBackupWithScope(ctx, op, contracts.BackupScopeLocal); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
			t.Fatal("unbound remote backup", err)
		}
		target, err := s.ResolveTarget(ctx, p.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		ctx = WithTarget(ctx, target)
	}
	if _, err := s.AdmitBackupWithScope(ctx, op, contracts.BackupScopeLocal); err != nil {
		t.Fatal(err)
	}
	req, err := s.BackupRequest(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("f", 64)
	proof := contracts.DatabaseBackup{DatabaseBackupRequest: req, Format: contracts.DatabaseBackupFormat, CreatedAt: now, PostgresVersion: 170006,
		ImageID: "sha256:" + digest, TemplateSHA256: digest, SystemID: "111", Timeline: 1, StartLSN: "0/10", EndLSN: "0/20", Bytes: 1024, SHA256: digest,
		Assets: contracts.LocalBackupAssets{SHA256: digest, Bytes: 500, Files: 2}}
	r := exampleLease(0)
	r.Plan.SourceProjectID = p.ID
	r.Plan.RecoveryPointID = op.ID
	r.Report.Issues = nil
	r.Report.Recovery = &contracts.HARecoveryCheck{BackupID: op.ID, Revision: req.Revision, CreatedAt: now, ImageID: proof.ImageID, TemplateSHA256: proof.TemplateSHA256, PostgresVersion: proof.PostgresVersion}
	requireHAConflict(t, s.ReserveHA(ctx, r))
	if err = s.StartBackup(ctx, req, now); err != nil {
		t.Fatal(err)
	}
	if err = s.PublishBackup(ctx, req, proof, now); err != nil {
		t.Fatal(err)
	}
	r.Report.Recovery.PostgresVersion++
	requireHAConflict(t, s.ReserveHA(ctx, r))
	r.Report.Recovery.PostgresVersion--
	if err = s.ReserveHA(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckHAReservation(ctx, r); err != nil {
		t.Fatal(err)
	}
	if remote {
		if _, err := s.DB().Exec("UPDATE project_deployments SET node_id='node-b' WHERE project_id=?", p.ID); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.CheckHAReservation(ctx, r))
		if _, err := s.DB().Exec("UPDATE project_deployments SET node_id='node-a' WHERE project_id=?", p.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.DB().Exec("UPDATE projects SET config_revision=config_revision+1 WHERE id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.CheckHAReservation(ctx, r))
	if err = s.ReleaseHAReservation(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.ReserveHA(ctx, r))
}
