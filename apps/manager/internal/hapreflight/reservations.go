package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

type ReservationStore interface {
	ListHARecoveries(context.Context) ([]store.HARecovery, error)
	EnrollHARecovery(context.Context, store.HARecoveryRegistration) (store.HARecovery, error)
	RetireHARecovery(context.Context, string, int64) (store.HARecovery, error)
	ReportHARecovery(context.Context, string, []byte, []byte) (store.HARecovery, error)
	StageStore
	AllocationStore
	ServerStore
	TrustStore
	WorkspaceStore
	DCSStore
	SeedStore
	PrimaryStore
	GatewayStore
	AppStore
	WriterStore
	StandbyStore
	SwitchStore
	ReserveHA(context.Context, contracts.HAReservation) error
	ListHAReservations(context.Context) ([]contracts.HAReservation, error)
	HAReservation(context.Context, string) (contracts.HAReservation, error)
	CheckHAReservation(context.Context, contracts.HAReservation) error
	ReleaseHAReservation(context.Context, string) error
}

type ReservationAgent interface {
	ApplyHAGateway(context.Context, contracts.HAGatewayRequest) error
	ApplyHAApp(context.Context, contracts.HAAppRequest) error
	ApplyHAWriter(context.Context, contracts.HAWriterRequest) error
	ApplyHASwitch(context.Context, contracts.HASwitchRequest) error
	ApplyHAStandby(context.Context, contracts.HAStandbyRequest) ([]byte, error)
	ApplyHAPrimary(context.Context, contracts.HAPrimaryRequest) error
	ApplyHASeed(context.Context, contracts.HASeedRequest) (string, error)
	ApplyHADCS(context.Context, contracts.HADCSRequest) error
	ApplyHAWorkspace(context.Context, contracts.HAWorkspaceRequest) error
	ApplyHATrust(context.Context, contracts.HATrustRequest) error
	VerifyHA(context.Context, contracts.HAPrepareRequest) error
	ApplyHAStage(context.Context, contracts.HAStageRequest) error
}

// Keep write admission distinct from the read-only preflight endpoint.
type Reservations struct {
	AutoPrepareTrust bool
	Checks           *Service
	Store            ReservationStore
	Agent            ReservationAgent
	Cipher           *secrets.Cipher
}

func eligible(p contracts.HAPreflightPlan, report contracts.HAPreflightReport) bool {
	if report.DeploymentAllowed || len(report.Members) != 3 || len(report.ReleaseBlockers) == 0 {
		return false
	}
	for i, m := range report.Members {
		if !m.Usable || m.ID != p.Members[i].NodeID || m.Generation != p.Members[i].Generation {
			return false
		}
	}
	if p.SourceProjectID == "" && p.RecoveryPointID == "" {
		return len(report.Issues) == 1 && report.Issues[0].Code == "recovery_missing" && report.Recovery == nil
	}
	return len(report.Issues) == 0 && report.Recovery != nil && report.Recovery.BackupID == p.RecoveryPointID
}

func (s Reservations) Reserve(ctx context.Context, plan contracts.HAPreflightPlan) (contracts.HAReservation, error) {
	var empty contracts.HAReservation
	report, err := s.Checks.Check(ctx, plan)
	if err != nil {
		return empty, err
	}
	if !eligible(plan, report) {
		return empty, store.ErrHAConflict
	}
	var id [16]byte
	rand.Read(id[:])
	now := time.Now().UTC()
	r := contracts.HAReservation{ID: hex.EncodeToString(id[:]), Plan: plan, Report: report, CreatedAt: now, ExpiresAt: now.Add(contracts.HAPrepareTTL)}
	if err := s.Store.ReserveHA(ctx, r); err != nil {
		return empty, err
	}
	return r, nil
}

func matches(r contracts.HAReservation, report contracts.HAPreflightReport) bool {
	if !eligible(r.Plan, report) || !eligible(r.Plan, r.Report) {
		return false
	}
	for i, old := range r.Report.Members {
		m := report.Members[i]
		if m.AgentSHA256 != old.AgentSHA256 || m.FailureDomain != old.FailureDomain || !slices.Equal(m.Capabilities, old.Capabilities) {
			return false
		}
	}
	if prev := r.Report.Recovery; prev != nil {
		next := report.Recovery
		return next != nil && next.Revision == prev.Revision && next.TemplateSHA256 == prev.TemplateSHA256 && next.PostgresVersion == prev.PostgresVersion && next.ImageID == prev.ImageID && next.CreatedAt.Equal(prev.CreatedAt)
	}
	return true
}

func serviceReplicas(p contracts.HAPreflightPlan, i int) map[string]int {
	services := make(map[string]int)
	for _, service := range p.Services {
		services[service.Name] = service.Replicas[i]
	}
	return services
}

func preparation(r contracts.HAReservation, i int) contracts.HAPrepareRequest {
	seat, b := r.Plan.Members[i], r.Plan.Budget
	return contracts.HAPrepareRequest{
		ReservationID: r.ID, NodeID: seat.NodeID, Generation: seat.Generation, Seat: string(rune('A' + i)),
		AgentSHA256: r.Report.Members[i].AgentSHA256, ExpiresAt: r.ExpiresAt,
		Ports: r.Plan.MemberPorts(i), Services: serviceReplicas(r.Plan, i),
		FreeCores: b.FreeCores, FreeMemoryGiB: b.FreeMemoryGiB, FreeDiskGiB: b.FreeDiskGiB,
	}
}

func placements(p contracts.HAPreflightPlan) [3]haconfig.Placement {
	var result [3]haconfig.Placement
	for i, m := range p.Members {
		result[i] = haconfig.Placement{NodeID: m.NodeID, WriterPort: p.MemberPorts(i)["writer"]}
	}
	return result
}

func (s Reservations) Verify(ctx context.Context, id string) (contracts.HAVerification, error) {
	var out contracts.HAVerification
	r, err := s.Store.HAReservation(ctx, id)
	if err != nil {
		return out, err
	}
	ctx, stop := context.WithDeadline(ctx, r.ExpiresAt)
	defer stop()
	// Exclude only this reservation in read-only port lookups. The two
	// transactional ownership checks below still require every original claim.
	report, err := s.Checks.Check(store.WithHAReservation(ctx, id), r.Plan)
	if err != nil {
		return out, err
	}
	out.Report = report
	out.Members = make([]contracts.HAVerifiedMember, 3)
	for i, seat := range r.Plan.Members {
		out.Members[i] = contracts.HAVerifiedMember{
			Seat: string(rune('A' + i)), NodeID: seat.NodeID,
			Ports: r.Plan.MemberPorts(i), Services: serviceReplicas(r.Plan, i),
			Message: "Inventory changed or preflight failed. Review the plan and reserve again.",
		}
	}
	if !matches(r, report) {
		return out, nil
	}
	r.Report = report
	if err := s.Store.CheckHAReservation(ctx, r); err != nil {
		return contracts.HAVerification{}, err
	}
	select {
	case s.Checks.slots <- struct{}{}:
		defer func() { <-s.Checks.slots }()
	default:
		return contracts.HAVerification{}, ErrBusy
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range r.Plan.Members {
		m := &out.Members[i]
		req := preparation(r, i)
		wg.Go(func() {
			err := s.Agent.VerifyHA(probeCtx, req)
			switch {
			case err == nil:
				m.Verified = true
				m.Message = "Agent verified its build, ports and available capacity."
			case errors.Is(err, nodes.ErrHAPrepareUnsupported):
				m.Message = "Update this Agent to support reservation verification."
			default:
				m.Message = "Agent verification failed. Check connectivity, ports and capacity."
			}
		})
	}
	wg.Wait()
	// A concurrent release or rotation must invalidate even three successful replies.
	if err := s.Store.CheckHAReservation(ctx, r); err != nil {
		return contracts.HAVerification{}, err
	}
	out.Verified = !slices.ContainsFunc(out.Members, func(m contracts.HAVerifiedMember) bool { return !m.Verified })
	if out.Verified {
		preview, err := haconfig.Render("sbi-ha-"+r.ID, r.Plan.Replication, r.Plan.Budget.MaxConnections, r.Plan.SourceProjectID != "", placements(r.Plan))
		if err != nil {
			return contracts.HAVerification{}, err
		}
		out.DatabasePreview = preview
	}
	return out, nil
}
