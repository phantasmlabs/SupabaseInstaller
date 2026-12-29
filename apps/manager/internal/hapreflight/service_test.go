package hapreflight

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/backups"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

type agents struct {
	data      []nodes.Status
	bad       string
	listCalls int
	probes    atomic.Int32
}

func (a *agents) List(context.Context) ([]nodes.Status, error) {
	a.listCalls++
	out := slices.Clone(a.data)
	if a.listCalls > 1 && a.bad == "rotate" {
		out[1].Generation++
	}
	if a.bad == "failed" {
		return nil, errors.New("private database details")
	}
	return out, nil
}
func (a *agents) PortRange() (int, int) { return 8100, 8199 }
func (a *agents) AgentBuild(_ context.Context, id string, generation int64) (nodeidentity.AgentBuild, error) {
	a.probes.Add(1)
	for _, n := range a.data {
		if n.ID == id && n.Generation == generation && n.State == "active" && n.Online && id != "local" {
			b := nodeidentity.AgentBuild{SHA256: strings.Repeat("f", 64), Capabilities: n.Capabilities}
			if id == "node-b" {
				switch a.bad {
				case "build":
					b.SHA256 = strings.Repeat("b", 64)
				case "capabilities":
					b.Capabilities = nodeidentity.Capabilities(1)
				case "legacy":
					return nodeidentity.AgentBuild{}, errors.New("unsupported")
				}
			}
			return b, nil
		}
	}
	panic("attempt to probe a stale or local identity")
}
func (a *agents) Resources(_ context.Context, id string, _ int64) (contracts.HostResources, error) {
	r := contracts.HostResources{CollectedAt: time.Now(), CPUCores: 4, CPUPercent: 50, MemoryTotalBytes: 8 << 30, MemoryUsedBytes: 4 << 30, DiskTotalBytes: 100 << 30, DiskUsedBytes: 50 << 30}
	if id == "node-c" {
		switch a.bad {
		case "stale":
			r.CollectedAt = time.Now().Add(-time.Minute)
		case "resources":
			r.DiskUsedBytes++
			r.MemoryUsedBytes++
			r.CPUPercent = 50.1
		case "offline":
			return contracts.HostResources{}, errors.New("private address")
		}
	}
	return r, nil
}
func (a *agents) PlanningPort(_ context.Context, id string, _ int64, port int) (bool, error) {
	if id == "node-a" && port == 8103 {
		if a.bad == "busy" {
			return false, nil
		}
		if a.bad == "port" {
			return false, errors.New("private address")
		}
	}
	return true, nil
}

func fixture() (*Service, *agents, contracts.HAPreflightPlan) {
	p := Example(8100)
	p.Ingress.HTTPHost, p.Ingress.SQLHost, p.Ingress.WriterHost = "api.example.com", "sql.example.com", "writer.example.com"
	p.RequireZeroLoss, p.AllowWritePause = true, true
	p.SourceProjectID, p.RecoveryPointID = "source", "point"
	a := &agents{}
	for i := range p.Members {
		id := fmt.Sprintf("node-%c", 'a'+i)
		p.Members[i].NodeID, p.Members[i].Generation = id, int64(i+1)
		a.data = append(a.data, nodes.Status{Registration: nodes.Registration{ID: id, Address: fmt.Sprintf("10.1.%d.2:9443", i), FailureDomain: fmt.Sprintf("zone-%c", 'a'+i)},
			State: "active", Online: true, Generation: int64(i + 1), Capabilities: nodeidentity.Capabilities(2)})
	}
	s := New(a, nil, nil)
	s.listProjects = func(context.Context) ([]contracts.Project, error) {
		return []contracts.Project{{ID: "source", Slug: "original", ConfigurationRevision: 9, Deployment: contracts.LocalDeployment()}, {ID: "inaccessible"}}, nil
	}
	created := time.Now().Add(-time.Minute)
	s.history = func(_ context.Context, id string) (backups.Overview, error) {
		if id != "source" {
			panic("lookup for unknown project")
		}
		b := &contracts.DatabaseBackup{
			DatabaseBackupRequest: contracts.DatabaseBackupRequest{BackupID: "point", ProjectID: id, Slug: "original", Revision: 9, Scope: "local"},
			CreatedAt:             created, Format: contracts.DatabaseBackupFormat, PostgresVersion: 170006, SystemID: "123", ImageID: "sha256:" + strings.Repeat("d", 64),
			TemplateSHA256: strings.Repeat("e", 64), Timeline: 1, StartLSN: "0/10", EndLSN: "0/20", Bytes: 1024, SHA256: strings.Repeat("f", 64),
			Assets: contracts.LocalBackupAssets{SHA256: strings.Repeat("a", 64), Files: 2, Bytes: 10},
		}
		return backups.Overview{Enabled: true, Reason: "ready", Jobs: []store.BackupJob{{OperationID: "point", Scope: "local", Status: contracts.OperationSucceeded, Backup: b}}}, nil
	}
	return s, a, p
}

func check(t *testing.T, s *Service, p contracts.HAPreflightPlan, codes ...string) contracts.HAPreflightReport {
	t.Helper()
	r, err := s.Check(t.Context(), p)
	if err != nil || r.DeploymentAllowed || len(r.ReleaseBlockers) < 3 || r.CheckedAt.IsZero() {
		t.Fatalf("release guard or evaluation failed: %+v %v", r, err)
	}
	for _, code := range codes {
		if !slices.ContainsFunc(r.Issues, func(v contracts.HAProblem) bool { return v.Code == code }) {
			t.Fatalf("missing %s in %+v", code, r.Issues)
		}
	}
	return r
}

func TestPlanningChecksActualSourceAndNeverAuthorizesDeployment(t *testing.T) {
	s, a, p := fixture()
	inv, err := s.Inventory(t.Context())
	if err != nil || len(inv.Nodes) != 3 || len(inv.Sources) != 1 || inv.Sources[0].Revision != 9 || inv.Nodes[0].CapabilityVersion != 2 || a.probes.Load() != 0 {
		t.Fatalf("inventory: %+v %v", inv, err)
	}
	r := check(t, s, p)
	if len(r.Issues) != 0 || r.Recovery == nil || r.Recovery.PostgresVersion != 170006 || len(r.Members) != 3 || len(r.DomainLoss) != 3 || a.probes.Load() != 3 {
		t.Fatalf("unexpected report: %+v", r)
	}
	for _, m := range r.Members {
		if !m.Usable || m.Resources == nil || len(m.FreePorts) != 4 || len(m.AgentSHA256) != 64 {
			t.Fatalf("member: %+v", m)
		}
	}
	for _, d := range r.DomainLoss {
		if d.SurvivingMembers != 2 || d.HTTP != 2 || d.SQL != 2 || d.Writer != 2 || d.PoolMargin != 68 || len(d.ServiceMargins) != 6 {
			t.Fatalf("survivors: %+v", d)
		}
		for _, m := range d.ServiceMargins {
			if m != 0 {
				t.Fatalf("unexpected margin: %+v", d)
			}
		}
	}
	// Direct = 3 * (10 + 8 + 6 + 20 + 5) + 5 + 10. The 32 Functions clients
	// are billed against Supavisor, not against PostgreSQL a second time.
	want := contracts.HAConnections{Limit: 250, Steady: 162, Overlap: 49, Operations: 10, Reconnect: 15, Headroom: 14, PoolClients: 132, PoolCapacity: 300}
	if r.Connections != want {
		t.Fatalf("budget: %+v", r.Connections)
	}
	slices.Reverse(p.Services)
	r2 := check(t, s, p)
	if r2.Connections != want || !reflect.DeepEqual(r.DomainLoss, r2.DomainLoss) {
		t.Fatal("service ordering changed capacity")
	}
}

func TestUnevenReplicasAndSharedFailureDomains(t *testing.T) {
	s, a, p := fixture()
	p.Services[1].Replicas = [3]int{3, 1, 0}
	p.Services[1].Surge = 2
	p.Budget.MaxConnections = 256
	r := check(t, s, p, "database_budget", "domain_capacity")
	if r.Connections.Headroom != 0 || r.Services[1].OneLossMargin != 1 || r.DomainLoss[0].ServiceMargins["postgrest"] != -1 {
		t.Fatalf("lost deployment overlap or uneven placement: %+v", r)
	}
	a.data[1].FailureDomain = "zone-a"
	p.Budget.ExternalClients = 175
	r = check(t, s, p, "domains", "quorum", "pooler_budget", "pooler_loss")
	if len(r.DomainLoss) != 2 || r.DomainLoss[0].SurvivingMembers != 1 || r.DomainLoss[0].PoolMargin != -107 {
		t.Fatalf("lost whole-domain failure: %+v", r.DomainLoss)
	}
}

func TestReadOnlyOrStaleMembersReceiveNoRequests(t *testing.T) {
	s, a, p := fixture()
	a.data[0].Capabilities = nodeidentity.Capabilities(1)
	a.data[1].Online = false
	p.Members[2].Generation++
	r := check(t, s, p, "node_capabilities", "node_offline", "node_changed", "ingress_redundancy", "replica_loss")
	if a.probes.Load() != 0 || r.Connections.PoolCapacity != 0 {
		t.Fatal("ineligible node was probed or counted")
	}
	s, a, p = fixture()
	p.Ingress.TLS = "managed"
	check(t, s, p, "node_capabilities")
	if a.probes.Load() != 0 {
		t.Fatal("probed unsupported TLS nodes")
	}
	for i := range a.data {
		a.data[i].Capabilities = nodeidentity.Capabilities(3)
	}
	if r = check(t, s, p); len(r.Issues) > 0 {
		t.Fatalf("eligible: %+v", r.Issues)
	}
}

func TestResourceIdentityAndLiveProbeFailures(t *testing.T) {
	for mode, codes := range map[string][]string{
		"resources": {"cpu", "memory", "disk"}, "stale": {"resources_unknown"}, "offline": {"resources_unknown"},
		"legacy": {"build_unknown"}, "capabilities": {"build_unknown"}, "build": {"build_mismatch"},
		"port": {"port_unknown"}, "busy": {"port_busy"}, "rotate": {"node_changed"},
	} {
		t.Run(mode, func(t *testing.T) {
			s, a, p := fixture()
			a.bad = mode
			r := check(t, s, p, codes...)
			if mode != "build" && r.Services[0].Usable != 2 {
				t.Fatal("failed node counted as usable")
			}
			if strings.Contains(fmt.Sprint(r.Issues), "private address") {
				t.Fatal("probe internals exposed")
			}
		})
	}
	s, a, p := fixture()
	a.data[1].Address = "10.1.0.2:9444"
	p.Members[2] = p.Members[0]
	check(t, s, p, "node_identity", "duplicate_node")
	if a.probes.Load() != 1 {
		t.Fatal("co-located or duplicate node probed twice")
	}
}

func TestRoutesReplicationAndProtectionPolicies(t *testing.T) {
	s, _, p := fixture()
	p.Ingress.WriterHost = "10.1.0.2"
	p.Ingress.Management, p.Ingress.Session, p.Ingress.Transaction, p.Ingress.Applications, p.Ingress.Direct = "member", "member", "member", "member", "member"
	p.Members[0].HTTP = false
	p.Members[1].HTTP = false
	p.Budget.Operations, p.Budget.Reconnect = 9, 0
	p.Storage, p.Replication = "local", "async"
	p.SourceProjectID, p.RecoveryPointID = "", ""
	r := check(t, s, p, "endpoint", "write_bypass", "direct_budget", "shared_storage", "reserves", "async_loss", "ingress_redundancy", "ingress_loss", "recovery_missing")
	bypasses := 0
	for _, iss := range r.Issues {
		if iss.Code == "write_bypass" {
			bypasses++
		}
	}
	if bypasses != 5 {
		t.Fatal("a write path was omitted")
	}
	p.Replication, p.AllowWritePause = "strict_sync", false
	p.Ingress.SessionPort = p.Ingress.TransactionPort
	p.Ingress.WriterPort = 7000
	check(t, s, p, "sync_pause", "port_conflict")
}

func TestAnEmptyGatewayDoesNotCountAsAnEndpoint(t *testing.T) {
	s, _, p := fixture()
	p.Services[0].Replicas = [3]int{2, 0, 0}
	r := check(t, s, p, "ingress_replica", "ingress_redundancy", "ingress_loss")
	if r.DomainLoss[0].HTTP != 0 {
		t.Fatal("credited an endpoint with no local gateway")
	}
}

func TestSourceEvidenceCannotBeSubstituted(t *testing.T) {
	for _, mode := range []string{"foreign", "different-revision", "database", "failed", "invalid", "repository", "missing"} {
		t.Run(mode, func(t *testing.T) {
			s, _, p := fixture()
			original := s.history
			want := "recovery_invalid"
			if mode == "missing" {
				p.SourceProjectID = "inaccessible"
				want = "source_unavailable"
			}
			if mode == "repository" {
				want = "repository"
			}
			s.history = func(ctx context.Context, id string) (backups.Overview, error) {
				h, err := original(ctx, id)
				switch mode {
				case "foreign":
					h.Jobs[0].Backup.ProjectID = "different"
				case "different-revision":
					h.Jobs[0].Backup.Revision--
				case "database":
					h.Jobs[0].Scope = ""
				case "failed":
					h.Jobs[0].Status = contracts.OperationFailed
				case "invalid":
					h.Jobs[0].Backup.Assets.Files = 0
				case "repository":
					h.Enabled = false
				}
				return h, err
			}
			if r := check(t, s, p, want); r.Recovery != nil {
				t.Fatal("used invalid evidence")
			}
		})
	}
}

func TestRejectsInvalidPlanBeforeAnyRead(t *testing.T) {
	for _, f := range []func(*contracts.HAPreflightPlan){
		func(p *contracts.HAPreflightPlan) { p.Mode = "standalone" }, func(p *contracts.HAPreflightPlan) { p.Mode = "" },
		func(p *contracts.HAPreflightPlan) { p.Members[0].NodeID = "local" }, func(p *contracts.HAPreflightPlan) { p.Members[0].Generation = 0 },
		func(p *contracts.HAPreflightPlan) { p.Replication = "automatic" }, func(p *contracts.HAPreflightPlan) { p.Ingress.TLS = "off" },
		func(p *contracts.HAPreflightPlan) { p.Services[1].Name = "gateway" }, func(p *contracts.HAPreflightPlan) { p.Services[5].Path = "pooler" },
		func(p *contracts.HAPreflightPlan) { p.Services[0].Pool = 3 }, func(p *contracts.HAPreflightPlan) { p.Services[0].Replicas[0] = -1 },
		func(p *contracts.HAPreflightPlan) { p.Budget.FreeMemoryGiB = 0 }, func(p *contracts.HAPreflightPlan) { p.Budget.MaxConnections = mathMaxInt },
	} {
		s, a, p := fixture()
		f(&p)
		if _, err := s.Check(t.Context(), p); !errors.Is(err, ErrInvalid) || a.listCalls != 0 {
			t.Fatalf("plan admitted: %v", err)
		}
	}
	s, a, p := fixture()
	a.bad = "failed"
	if _, err := s.Check(t.Context(), p); err == nil {
		t.Fatal("inventory error ignored")
	}
	s.slots <- struct{}{}
	s.slots <- struct{}{}
	if _, err := s.Check(t.Context(), p); !errors.Is(err, ErrBusy) {
		t.Fatal("missing probe limit")
	}
}

const mathMaxInt = int(^uint(0) >> 1)
