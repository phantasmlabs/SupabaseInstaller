// Package habootstrap verifies a Manager's completed, fresh HA stage for an
// isolated bootstrap. It neither reads files nor starts any services.
package habootstrap

import (
	"bytes"
	"errors"
	"slices"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeidentity"
)

var (
	errStage    = errors.New("invalid or expired HA stage")
	errPlan     = errors.New("HA reservation is not a verified fresh bootstrap")
	errMember   = errors.New("HA member does not match the reserved seat")
	errArtifact = errors.New("HA artifact differs from the verified configuration")
)

// Assemble takes the stage and original reservation snapshot from the trusted
// Manager. That snapshot is authoritative for policy fields outside the Agent
// protocol. The three Agent files are untrusted bytes in A/B/C order. No part
// of them is parsed into the preview or used as a command, path or destination.
func Assemble(stage contracts.HAStage, reservation contracts.HAReservation, artifacts [3][]byte, now time.Time) (*haconfig.Preview, error) {
	verified, err := verifyStage(stage, reservation, now)
	if err != nil {
		return nil, err
	}
	for i, expected := range verified.artifacts {
		if !bytes.Equal(expected, artifacts[i]) {
			return nil, errArtifact
		}
	}
	return verified.preview, nil
}

type verifiedStage struct {
	preview   *haconfig.Preview
	artifacts [3][]byte
}

// verifyStage authenticates the three recorded digests against the original
// reservation. Assemble also compares the actual files for a local bootstrap.
func verifyStage(stage contracts.HAStage, reservation contracts.HAReservation, now time.Time) (*verifiedStage, error) {
	if !liveStage(stage, reservation, now) {
		return nil, errStage
	}
	p, report := reservation.Plan, reservation.Report
	if !freshPlan(p, report) {
		return nil, errPlan
	}
	var placements [3]haconfig.Placement
	var checks [3]contracts.HAPrepareRequest
	domains := make(map[string]bool)
	for i, seat := range p.Members {
		record, observed := stage.Members[i], report.Members[i]
		label := string(rune('A' + i))
		ports := p.MemberPorts(i)
		if record.Seat != label || record.NodeID != seat.NodeID || record.State != "verified" ||
			observed.ID != seat.NodeID || observed.Generation != seat.Generation ||
			observed.AgentSHA256 != report.Members[0].AgentSHA256 || domains[observed.FailureDomain] ||
			!validObservation(observed, ports, seat.HTTP && p.Ingress.TLS == "managed", report.CheckedAt, p.Budget) {
			return nil, errMember
		}
		domains[observed.FailureDomain] = true
		placements[i] = haconfig.Placement{NodeID: seat.NodeID, WriterPort: ports["writer"]}
		replicas := make(map[string]int, len(p.Services))
		for _, service := range p.Services {
			replicas[service.Name] = service.Replicas[i]
		}
		checks[i] = contracts.HAPrepareRequest{
			ReservationID: reservation.ID, NodeID: seat.NodeID, Generation: seat.Generation, Seat: label,
			AgentSHA256: observed.AgentSHA256, ExpiresAt: reservation.ExpiresAt, Ports: ports, Services: replicas,
			FreeCores: p.Budget.FreeCores, FreeMemoryGiB: p.Budget.FreeMemoryGiB, FreeDiskGiB: p.Budget.FreeDiskGiB,
		}
	}
	var result verifiedStage
	for i, check := range checks {
		req := contracts.HAStageRequest{
			Action: "check", AttemptID: stage.ID, Prepare: check, Replication: p.Replication,
			MaxConnections: p.Budget.MaxConnections, Restoring: false, Placements: placements, SHA256: stage.Members[i].SHA256,
		}
		expected, err := req.CheckedArtifact(now)
		if err != nil {
			return nil, errArtifact
		}
		result.artifacts[i] = expected
	}
	preview, err := haconfig.Render("sbi-ha-"+reservation.ID, p.Replication, p.Budget.MaxConnections, false, placements)
	if err != nil || preview.Members[0].Initialization != "bootstrap" ||
		preview.Members[1].Initialization != "standby_clone" || preview.Members[2].Initialization != "standby_clone" {
		return nil, errPlan
	}
	result.preview = preview
	return &result, nil
}

func liveStage(s contracts.HAStage, r contracts.HAReservation, now time.Time) bool {
	return s.State == "staged" && len(s.ID) == 32 && len(r.ID) == 32 && s.ReservationID == r.ID &&
		!now.IsZero() && !r.CreatedAt.IsZero() && r.ExpiresAt.Equal(r.CreatedAt.Add(contracts.HAPrepareTTL)) &&
		s.ExpiresAt.Equal(r.ExpiresAt) && !s.CreatedAt.Before(r.CreatedAt) &&
		!s.UpdatedAt.Before(s.CreatedAt) && !s.UpdatedAt.After(now) && now.Before(s.ExpiresAt) &&
		!r.Report.CheckedAt.IsZero() && !r.Report.CheckedAt.After(r.CreatedAt) && r.CreatedAt.Sub(r.Report.CheckedAt) < 45*time.Second
}

func freshPlan(p contracts.HAPreflightPlan, r contracts.HAPreflightReport) bool {
	if p.Mode != contracts.DeploymentModeHA || p.SourceProjectID != "" || p.RecoveryPointID != "" || r.Recovery != nil ||
		r.DeploymentAllowed || len(r.ReleaseBlockers) == 0 || len(r.Issues) != 1 || r.Issues[0].Code != "recovery_missing" ||
		len(r.Members) != len(p.Members) || len(p.Services) != 6 || len(r.Services) != len(p.Services) ||
		r.Connections.Limit != p.Budget.MaxConnections || r.Connections.Headroom <= 0 ||
		p.Storage != "shared" || (p.Replication == "strict_sync" && !p.AllowWritePause) || (p.Replication == "async" && p.RequireZeroLoss) {
		return false
	}
	ingress := p.Ingress
	if (ingress.TLS != "external" && ingress.TLS != "managed") || ingress.Applications != "writer" ||
		ingress.Management != "writer" || ingress.Session != "writer" || ingress.Transaction != "writer" ||
		(ingress.Direct != "disabled" && ingress.Direct != "writer") || (ingress.Direct == "disabled") != (p.Budget.DirectClients == 0) {
		return false
	}
	for i, service := range p.Services {
		evidence := r.Services[i]
		total := 0
		for j, count := range service.Replicas {
			if count < 0 || count > 100 || count == 0 &&
				(service.Name == "gateway" && p.Members[j].HTTP || service.Name == "supavisor" && p.Members[j].SQL) {
				return false
			}
			total += count
		}
		if evidence.Name != service.Name || evidence.Planned != total || evidence.Usable != total ||
			evidence.MinimumReady != service.MinimumReady || evidence.Surge != service.Surge ||
			service.Surge < 0 || service.Surge > 100 || service.MinimumReady < 1 ||
			total-slices.Max(service.Replicas[:]) < service.MinimumReady {
			return false
		}
	}
	return true
}

func validObservation(m contracts.HAMemberCheck, ports map[string]int, managed bool, checked time.Time, budget contracts.HABudget) bool {
	if !m.Usable || !m.Online || m.State != "active" || !nodeidentity.ValidName(m.FailureDomain) ||
		m.LastSeen.IsZero() || m.LastSeen.After(checked) || len(m.FreePorts) != len(ports) ||
		(m.CapabilityVersion != 2 && m.CapabilityVersion != 3) || managed && m.CapabilityVersion != 3 ||
		!slices.Equal(m.Capabilities, nodeidentity.Capabilities(m.CapabilityVersion)) {
		return false
	}
	for _, port := range ports {
		if !slices.Contains(m.FreePorts, port) {
			return false
		}
	}
	// The report is historical evidence for the reservation. Measure the
	// sample's age at the check, not at assembly later in the lease.
	h := m.Resources
	return h != nil && checked.Sub(h.CollectedAt) >= -5*time.Second && checked.Sub(h.CollectedAt) < 45*time.Second &&
		h.CPUCores > 0 && h.CPUPercent >= 0 && h.CPUPercent <= 100 &&
		float64(h.CPUCores)*(100-h.CPUPercent) >= 100*float64(budget.FreeCores) &&
		h.MemoryUsedBytes <= h.MemoryTotalBytes && (h.MemoryTotalBytes-h.MemoryUsedBytes)>>30 >= uint64(budget.FreeMemoryGiB) &&
		h.DiskUsedBytes <= h.DiskTotalBytes && (h.DiskTotalBytes-h.DiskUsedBytes)>>30 >= uint64(budget.FreeDiskGiB)
}
