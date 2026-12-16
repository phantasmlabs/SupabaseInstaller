package habootstrap

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeidentity"
)

type sample struct {
	stage       contracts.HAStage
	reservation contracts.HAReservation
	files       [3][]byte
	now         time.Time
}

// Construct the three independent inputs as a Manager would. Use different
// node names, generations, listener assignments and limits than the lab.
func fixture(t *testing.T, policy string) sample {
	t.Helper()
	created := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	p := contracts.HAPreflightPlan{
		Mode: contracts.DeploymentModeHA, Storage: "shared", Replication: policy, AllowWritePause: true,
		Ingress: contracts.HAIngress{HTTPHost: "api.example.test", SQLHost: "sql.example.test", WriterHost: "writer.example.test",
			HTTPPort: 8000, SessionPort: 8001, TransactionPort: 8002, WriterPort: 8003,
			TLS: "external", Applications: "writer", Management: "writer", Session: "writer", Transaction: "writer", Direct: "disabled"},
		Budget: contracts.HABudget{MaxConnections: 192, FreeCores: 2, FreeMemoryGiB: 4, FreeDiskGiB: 50,
			PoolerInternal: 3, PoolerClients: 100, ExternalClients: 10, Realtime: 5, OtherDirect: 10, Operations: 10, Reconnect: 5},
	}
	report := contracts.HAPreflightReport{CheckedAt: created, Issues: []contracts.HAProblem{{Code: "recovery_missing"}},
		ReleaseBlockers: []contracts.HAProblem{{Code: "role_fencing"}},
		Connections:     contracts.HAConnections{Limit: 192, Steady: 107, Reconnect: 5, Operations: 10, Headroom: 70, PoolClients: 10, PoolCapacity: 400}}
	for _, name := range []string{"gateway", "postgrest", "auth", "storage", "functions", "supavisor"} {
		service := contracts.HAServicePlan{Name: name, Replicas: [3]int{1, 2, 1}, MinimumReady: 2, Pool: 4, Path: "direct"}
		if name == "gateway" {
			service.Pool, service.Path = 0, "none"
		}
		p.Services = append(p.Services, service)
		backend := 4 * service.Pool
		if name == "supavisor" {
			backend += 4 * p.Budget.PoolerInternal
		}
		report.Services = append(report.Services, contracts.HAServiceCheck{Name: name, Planned: 4, Usable: 4, MinimumReady: 2, OneLossMargin: 1, Backend: backend})
	}
	for i, id := range []string{"east", "north", "west"} {
		seat := contracts.HASeat{NodeID: id, Generation: int64(5 + i), HTTP: true, SQL: i != 2, Writer: i != 1}
		p.Members[i] = seat
		m := contracts.HAMemberCheck{
			HAInventoryNode: contracts.HAInventoryNode{ID: id, Generation: seat.Generation, FailureDomain: "zone-" + id,
				State: "active", Online: true, LastSeen: created, CapabilityVersion: 2, Capabilities: nodeidentity.Capabilities(2)},
			AgentSHA256: strings.Repeat("3", 64), Usable: true,
			Resources: &contracts.HostResources{CollectedAt: created, CPUCores: 4, CPUPercent: 25, MemoryTotalBytes: 8 << 30, DiskTotalBytes: 100 << 30},
		}
		for _, port := range p.MemberPorts(i) {
			m.FreePorts = append(m.FreePorts, port)
		}
		report.Members = append(report.Members, m)
	}
	r := contracts.HAReservation{ID: strings.Repeat("1", 32), Plan: p, Report: report, CreatedAt: created, ExpiresAt: created.Add(contracts.HAPrepareTTL)}
	stage := contracts.HAStage{ID: strings.Repeat("2", 32), ReservationID: r.ID, State: "staged",
		CreatedAt: created.Add(time.Second), UpdatedAt: created.Add(2 * time.Second), ExpiresAt: r.ExpiresAt}
	s := sample{stage: stage, reservation: r, now: created.Add(10 * time.Minute)}
	s.render(t)
	return s
}

func (s *sample) render(t *testing.T) {
	t.Helper()
	r, p := s.reservation, s.reservation.Plan
	var placements [3]haconfig.Placement
	for i, seat := range p.Members {
		placements[i] = haconfig.Placement{NodeID: seat.NodeID, WriterPort: p.MemberPorts(i)["writer"]}
	}
	for i, seat := range p.Members {
		req := contracts.HAStageRequest{
			AttemptID: s.stage.ID, Action: "stage", Placements: placements, Replication: p.Replication, MaxConnections: p.Budget.MaxConnections,
			Restoring: p.SourceProjectID != "",
			Prepare: contracts.HAPrepareRequest{
				ReservationID: r.ID, NodeID: seat.NodeID, Generation: seat.Generation, ExpiresAt: r.ExpiresAt,
				Seat: string(rune('A' + i)), AgentSHA256: r.Report.Members[i].AgentSHA256, Ports: p.MemberPorts(i),
				Services: map[string]int{}, FreeCores: p.Budget.FreeCores, FreeMemoryGiB: p.Budget.FreeMemoryGiB, FreeDiskGiB: p.Budget.FreeDiskGiB,
			},
		}
		for _, service := range p.Services {
			req.Prepare.Services[service.Name] = service.Replicas[i]
		}
		data, err := req.Artifact()
		if err != nil {
			t.Fatal(err)
		}
		s.files[i] = data
		s.stage.Members[i] = contracts.HAStageMember{Seat: req.Prepare.Seat, NodeID: seat.NodeID, State: "verified", SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	}
}

func TestAssembleReturnsOnlyTheTrustedPreview(t *testing.T) {
	for _, policy := range []string{"async", "strict_sync"} {
		s := fixture(t, policy)
		want, err := haconfig.Render("sbi-ha-"+s.reservation.ID, policy, 192, false, [3]haconfig.Placement{
			{NodeID: "east", WriterPort: 8003}, {NodeID: "north"}, {NodeID: "west", WriterPort: 8003},
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Assemble(s.stage, s.reservation, s.files, s.now)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected preview for %s: %v", policy, err)
		}
		// The preview must remain valid if a caller reuses its input buffers.
		clear(s.files[0])
		if !reflect.DeepEqual(got, want) {
			t.Fatal("preview depends on mutable input")
		}
	}
}

func TestAssembleRejectsUntrustedEvidence(t *testing.T) {
	for name, mutate := range map[string]func(*sample){
		"expired":                 func(s *sample) { s.now = s.stage.ExpiresAt },
		"future update":           func(s *sample) { s.stage.UpdatedAt = s.now.Add(time.Second) },
		"post-reservation report": func(s *sample) { s.reservation.Report.CheckedAt = s.stage.CreatedAt },
		"stale report":            func(s *sample) { s.reservation.Report.CheckedAt = s.reservation.CreatedAt.Add(-45 * time.Second) },
		"backdated stage":         func(s *sample) { s.stage.CreatedAt = s.reservation.CreatedAt.Add(-time.Second) },
		"changed lease":           func(s *sample) { s.stage.ExpiresAt = s.stage.ExpiresAt.Add(time.Second) },
		"extended lease":          func(s *sample) { s.reservation.CreatedAt = s.reservation.CreatedAt.Add(-time.Minute) },
		"reservation":             func(s *sample) { s.stage.ReservationID = strings.Repeat("0", 32) },
		"malformed attempt":       func(s *sample) { s.stage.ID = strings.Repeat("/", 32) },
		"wrong state":             func(s *sample) { s.stage.State = "staging" },
		"discard in progress":     func(s *sample) { s.stage.State = "discarding" },
		"unverified":              func(s *sample) { s.stage.Members[2].State = "staged" },
		"wrong seat":              func(s *sample) { s.stage.Members[0].Seat = "B" },
		"wrong node":              func(s *sample) { s.stage.Members[0].NodeID = "west" },
		"missing file":            func(s *sample) { s.files[2] = nil },
		"oversized file":          func(s *sample) { s.files[0] = make([]byte, 1<<20) },
		"corruption":              func(s *sample) { s.files[1][7] ^= 1 },
		"changed digest":          func(s *sample) { s.stage.Members[1].SHA256 = strings.Repeat("0", 64) },
		"swapped files":           func(s *sample) { s.files[1], s.files[2] = s.files[2], s.files[1] },
		"forged digest": func(s *sample) {
			s.files[0] = bytes.Replace(s.files[0], []byte("bootstrap"), []byte("restore"), 1)
			s.stage.Members[0].SHA256 = fmt.Sprintf("%x", sha256.Sum256(s.files[0]))
		},
		"cross-attempt": func(s *sample) {
			other := *s
			other.stage.ID = strings.Repeat("f", 32)
			other.render(t)
			s.files[1], s.stage.Members[1] = other.files[1], other.stage.Members[1]
		},
		"missing report seats": func(s *sample) { s.reservation.Report.Members = nil },
		"extra report seat": func(s *sample) {
			s.reservation.Report.Members = append(s.reservation.Report.Members, contracts.HAMemberCheck{})
		},
		"missing issues":             func(s *sample) { s.reservation.Report.Issues = nil },
		"missing service":            func(s *sample) { s.reservation.Plan.Services = nil },
		"truncated service evidence": func(s *sample) { s.reservation.Report.Services = s.reservation.Report.Services[:1] },
		"empty replica count":        func(s *sample) { s.reservation.Plan.Services[2].Replicas[1] = 0 },
		"moved replica":              func(s *sample) { s.reservation.Plan.Services[0].Replicas = [3]int{2, 1, 1} },
		"missing ports":              func(s *sample) { s.reservation.Report.Members[0].FreePorts = nil },
		"changed ports":              func(s *sample) { s.reservation.Plan.Ingress.WriterPort++ },
		"writer bypass":              func(s *sample) { s.reservation.Plan.Ingress.Management = "member" },
		"unsupported ingress":        func(s *sample) { s.reservation.Plan.Ingress.TLS = "unknown" },
		"overloaded after seat loss": func(s *sample) {
			s.reservation.Plan.Services[0].MinimumReady = 3
			s.reservation.Report.Services[0].MinimumReady = 3
		},
		"generation mismatch": func(s *sample) { s.reservation.Report.Members[1].Generation++ },
		"changed both generations": func(s *sample) {
			s.reservation.Plan.Members[1].Generation++
			s.reservation.Report.Members[1].Generation++
		},
		"wrong build": func(s *sample) { s.reservation.Report.Members[2].AgentSHA256 = strings.Repeat("f", 64) },
		"same domain": func(s *sample) {
			s.reservation.Report.Members[1].FailureDomain = s.reservation.Report.Members[2].FailureDomain
		},
		"empty sample":      func(s *sample) { s.reservation.Report.Members[2].Resources = nil },
		"invalid sample":    func(s *sample) { s.reservation.Report.Members[2].Resources.CPUPercent = math.NaN() },
		"offline":           func(s *sample) { s.reservation.Report.Members[1].Online = false },
		"production":        func(s *sample) { s.reservation.Report.DeploymentAllowed = true },
		"single node":       func(s *sample) { s.reservation.Plan.Mode = contracts.DeploymentModeStandalone },
		"wrong budget":      func(s *sample) { s.reservation.Plan.Budget.FreeMemoryGiB++ },
		"changed policy":    func(s *sample) { s.reservation.Plan.Replication = "async" },
		"source":            func(s *sample) { s.reservation.Plan.SourceProjectID = "source"; s.render(t) },
		"recovery point":    func(s *sample) { s.reservation.Plan.RecoveryPointID = "backup" },
		"recovery evidence": func(s *sample) { s.reservation.Report.Recovery = &contracts.HARecoveryCheck{} },
	} {
		t.Run(name, func(t *testing.T) {
			s := fixture(t, "strict_sync")
			mutate(&s)
			if got, err := Assemble(s.stage, s.reservation, s.files, s.now); err == nil || got != nil {
				t.Fatal("invalid stage returned a preview")
			}
		})
	}
}
