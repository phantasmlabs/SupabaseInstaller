package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

func activateTargetNode(t *testing.T, s *Store) {
	t.Helper()
	n, digest, cert, credential := testNode(t, "node-a", "10.0.0.1:9443")
	if _, err := s.InviteNode(t.Context(), n, digest, nodeTime); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollNode(t.Context(), n.ID, 1, digest, cert, credential, nodeTime); err != nil {
		t.Fatal(err)
	}
}

func TestOperationTargetUpgradePreservesBindingsAndReadOnlyHeartbeat(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	db := seedDeploymentPortStore(t, path)
	for _, file := range []string{"018_node_scoped_ports.sql", "019_managed_nodes.sql"} {
		script, err := migrationFiles.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations VALUES(?,?)`, file[:3], formatTime(nodeTime)); err != nil {
			t.Fatal(err)
		}
	}
	old := &Store{db: db}
	activateTargetNode(t, old)
	if err := old.RecordNodeHeartbeat(ctx, "node-a", 1, nodeTime); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := s.GetNode(ctx, "node-a"); err != nil || !n.LastSeen.Equal(nodeTime) || !slices.Equal(n.Capabilities, nodeidentity.CapabilitiesV1()) || n.Credential.Version != 1 {
		t.Fatalf("lost v1 heartbeat or credential: %v", err)
	}
	want := Target{ProjectID: "p", Slug: "bee", Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeStandalone, NodeID: "node-a", Generation: 5}, NodeGeneration: 1}
	if got, err := s.ResolveTarget(ctx, "p", "op"); err != nil || got != want {
		t.Fatalf("legacy operation target = %+v, %v", got, err)
	}
	if _, err := s.DB().Exec(`DELETE FROM operation_targets WHERE operation_id='op'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.ResolveTarget(ctx, "p", "op"); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("missing binding silently regenerated: %v", err)
	}
}

func TestAllOperationAdmissionsFenceTheOriginalTarget(t *testing.T) {
	for _, typ := range []contracts.OperationType{contracts.OperationCreate, contracts.OperationRestart, contracts.OperationDeployFunction, contracts.OperationUpdateConfig} {
		t.Run(string(typ), func(t *testing.T) {
			s := openTestStore(t)
			ctx := t.Context()
			activateTargetNode(t, s)
			p, cfg := createNodeProject(t, s, "one", "node-a")
			other, _ := createNodeProject(t, s, "two", "local")
			target, err := s.ResolveTarget(ctx, p.ID, "")
			if err != nil || target.NodeGeneration != 1 {
				t.Fatalf("current target = %+v, %v", target, err)
			}
			op := contracts.Operation{ID: "op", ProjectID: p.ID, Type: typ, Status: contracts.OperationQueued, CreatedAt: nodeTime}
			admit := func(ctx context.Context) error {
				switch typ {
				case contracts.OperationDeployFunction:
					_, err := s.AdmitFunctionOperation(ctx, op, "demo", "sha")
					return err
				case contracts.OperationUpdateConfig:
					input := nodeAdmission(p, cfg)
					input.Owner, input.Operation = op.ID, op
					_, _, err := s.AdmitConfiguration(ctx, input)
					return err
				default:
					return s.CreateOperation(ctx, op, "QUEUED", nil)
				}
			}
			stale := target
			stale.NodeGeneration++
			if err := admit(WithTarget(ctx, stale)); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
				t.Fatalf("stale target admitted: %v", err)
			}
			if _, err := s.GetOperation(ctx, op.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("leaked operation after failed admission: %v", err)
			}
			if err := admit(WithTarget(ctx, target)); err != nil {
				t.Fatal(err)
			}
			if got, err := s.ResolveTarget(ctx, p.ID, op.ID); err != nil || got != target {
				t.Fatalf("operation binding = %+v, %v", got, err)
			}
			if _, err := s.ResolveTarget(ctx, other.ID, op.ID); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
				t.Fatalf("cross-project operation accepted: %v", err)
			}
			if _, err := s.DB().Exec(`UPDATE projects SET slug='changed' WHERE id=?`, p.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ResolveTarget(ctx, p.ID, op.ID); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
				t.Fatalf("retargeted renamed project: %v", err)
			}
			if typ == contracts.OperationDeployFunction {
				changed := target
				changed.Slug = "changed"
				if err := admit(WithTarget(ctx, changed)); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
					t.Fatalf("reused function command from a different binding: %v", err)
				}
			}
			if _, err := s.DB().Exec(`UPDATE projects SET slug='one' WHERE id='one'; UPDATE project_deployments SET node_id='local' WHERE project_id='one'`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ResolveTarget(ctx, p.ID, op.ID); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
				t.Fatalf("remote operation fell back to local: %v", err)
			}
		})
	}
}

func TestCreateAndPortReservationsFenceRotatedNodeCredentials(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	activateTargetNode(t, s)
	p, cfg := projectFixture(), configurationFixture()
	p.Deployment = contracts.LocalDeployment()
	p.Deployment.NodeID = "node-a"
	target := Target{ProjectID: p.ID, Slug: p.Slug, Deployment: p.Deployment, NodeGeneration: 1}
	bound := WithTarget(ctx, target)
	mismatch := target
	mismatch.Slug = "different"
	if err := s.CreateProject(WithTarget(ctx, mismatch), p, cfg); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("created with wrong slug: %v", err)
	}
	if err := s.CreateProject(bound, p, cfg); err != nil {
		t.Fatal(err)
	}
	op := contracts.Operation{ID: "op", ProjectID: p.ID, Type: contracts.OperationCreate, Status: contracts.OperationQueued, CreatedAt: nodeTime}
	if err := s.CreateOperation(bound, op, "QUEUED", nil); err != nil {
		t.Fatal(err)
	}
	reserve := func(ctx context.Context, kind string, port int) (bool, error) {
		return s.TryReservePortsForDeployment(ctx, p.ID, p.Deployment, map[string]int{kind: port}, nodeTime)
	}
	if ok, err := reserve(bound, "API", 8000); !ok || err != nil {
		t.Fatalf("reserve current=%v, %v", ok, err)
	}
	if err := s.RecordNodeCapabilities(ctx, "node-a", 1, nodeTime, 3); err != nil {
		t.Fatal(err)
	}
	if initialized, err := s.NodeRuntimeInitialized(ctx, target); err != nil || initialized {
		t.Fatalf("new deployment initialized: %v %v", initialized, err)
	}
	if err := s.RecordNodeInstallation(bound, p.ID, op.ID); err != nil {
		t.Fatal(err)
	}
	n, _, cert, credential := testNode(t, "node-a", "10.0.0.1:9443")
	n.Generation = 1
	digest := nodeidentity.Digest("second")
	if _, err := s.RotateNode(ctx, n, digest, nodeTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveTarget(ctx, p.ID, ""); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("pending target resolved: %v", err)
	}
	if err := s.EnrollNode(ctx, n.ID, 2, digest, cert, credential, nodeTime); err != nil {
		t.Fatal(err)
	}
	if current, err := s.GetNode(ctx, n.ID); err != nil || len(current.Capabilities) != 0 || !current.LastSeen.IsZero() {
		t.Fatalf("rotation retained capabilities: %v", err)
	}
	if got, err := s.ResolveTarget(ctx, p.ID, ""); err != nil || got.NodeGeneration != 2 {
		t.Fatalf("new credential not visible: %+v, %v", got, err)
	} else if initialized, err := s.NodeRuntimeInitialized(ctx, got); err != nil || !initialized {
		t.Fatalf("credential rotation lost installation record: %v %v", initialized, err)
	}
	if _, err := s.ResolveTarget(ctx, p.ID, op.ID); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("old operation followed credential rotation: %v", err)
	}
	if ok, err := reserve(bound, "STUDIO", 8001); ok || !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("stale reservation %v, %v", ok, err)
	}
	if err := s.ReleasePortsForDeployment(bound, p.ID, p.Deployment); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("stale release: %v", err)
	}
	for name, write := range map[string]func() error{
		"allocation":  func() error { return s.PersistAllocatedConfiguration(bound, p.ID, cfg, nodeTime) },
		"publication": func() error { return s.MarkConfigurationGoodOwned(bound, p.ID, 1, op.ID, 1, "DONE", nodeTime) },
		"status": func() error {
			return s.UpdateProjectStatus(bound, p.ID, contracts.ProjectStatusRunning, contracts.HealthHealthy)
		},
		"delete": func() error { return s.DeleteProject(bound, p.ID) },
	} {
		if err := write(); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
			t.Fatalf("stale %s write: %v", name, err)
		}
	}
	if after, err := s.GetProject(ctx, p.ID); err != nil || after.Status != p.Status {
		t.Fatalf("stale response changed project status or deleted metadata: %v", err)
	}
	q := p
	q.ID, q.Slug, cfg.General.Domain = "new", "new", "new.example.com"
	target.ProjectID, target.Slug = q.ID, q.Slug
	if err := s.CreateProject(WithTarget(ctx, target), q, cfg); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("created project on rotated node: %v", err)
	}
	if _, err := s.GetProject(ctx, q.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale creation leaked a project: %v", err)
	}
}

func TestNodeCapabilitiesFollowLatestHeartbeat(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	activateTargetNode(t, s)
	for i, version := range []int{1, 2, 3, 1} {
		now := nodeTime.Add(time.Duration(i+1) * time.Second)
		if err := s.RecordNodeCapabilities(ctx, "node-a", 1, now, version); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordNodeCapabilities(ctx, "node-a", 1, nodeTime, 3); err != nil {
			t.Fatal(err)
		}
		list, err := s.ListNodes(ctx)
		if err != nil || len(list) != 1 || !list[0].LastSeen.Equal(now) || !slices.Equal(list[0].Capabilities, nodeidentity.Capabilities(version)) {
			t.Fatalf("incorrect capabilities for version %d: %v", version, err)
		}
	}
	for _, version := range []int{0, 4} {
		if err := s.RecordNodeCapabilities(ctx, "node-a", 1, time.Now(), version); !errors.Is(err, ErrNodeUnavailable) {
			t.Fatalf("unknown capability version %d: %v", version, err)
		}
	}
	if err := s.RevokeNode(ctx, "node-a", 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	if revoked, err := s.GetNode(ctx, "node-a"); err != nil || len(revoked.Capabilities) != 0 || !revoked.LastSeen.IsZero() {
		t.Fatalf("revocation retained capabilities: %v", err)
	}
}

func TestOperationTargetsRejectUnsupportedMappingsAndPreserveReadErrors(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	p, _ := createNodeProject(t, s, "one", "local")
	op := contracts.Operation{ID: "op", ProjectID: p.ID, Type: contracts.OperationStart, Status: contracts.OperationQueued, CreatedAt: time.Now()}
	if err := s.CreateOperation(ctx, op, "QUEUED", nil); err != nil {
		t.Fatal(err)
	}
	if target, err := s.ResolveTarget(ctx, p.ID, op.ID); err != nil || target.NodeGeneration != 0 || target.Deployment != contracts.LocalDeployment() {
		t.Fatalf("local binding = %+v, %v", target, err)
	}
	if _, err := s.ResolveTarget(ctx, "absent", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent project: %v", err)
	}
	if _, err := s.ResolveTarget(ctx, p.ID, "unknown"); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("absent operation: %v", err)
	}
	for _, mutation := range []string{
		`UPDATE project_deployments SET generation=2`,
		`UPDATE project_deployments SET generation=1,mode='ha'`,
		`UPDATE project_deployments SET mode='standalone',node_id='missing'`,
		`DELETE FROM project_deployments`,
	} {
		if _, err := s.DB().Exec(mutation); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ResolveTarget(ctx, p.ID, ""); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
			t.Fatalf("invalid mapping resolved after %s: %v", mutation, err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ResolveTarget(canceled, p.ID, op.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost database read error: %v", err)
	}
}
