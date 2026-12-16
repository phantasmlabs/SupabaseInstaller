package hapreflight

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"slices"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/backups"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

var (
	ErrInvalid = errors.New("invalid HA plan")
	ErrBusy    = errors.New("HA checks are busy")
)

type agentReader interface {
	List(context.Context) ([]nodes.Status, error)
	Resources(context.Context, string, int64) (contracts.HostResources, error)
	PlanningPort(context.Context, string, int64, int) (bool, error)
	AgentBuild(context.Context, string, int64) (nodeidentity.AgentBuild, error)
	PortRange() (int, int)
}

// Only the three selected Agents are contacted, at most once per endpoint.
// The source is read through the existing backup history, never restored.
type Service struct {
	agents       agentReader
	listProjects func(context.Context) ([]contracts.Project, error)
	history      func(context.Context, string) (backups.Overview, error)
	slots        chan struct{}
}

func New(agents agentReader, projects *project.Service, recovery *backups.Service) *Service {
	s := &Service{agents: agents, slots: make(chan struct{}, 2)}
	if projects != nil {
		s.listProjects = projects.List
	}
	if recovery != nil {
		s.history = recovery.List
	}
	return s
}

func inventoryNode(n nodes.Status) contracts.HAInventoryNode {
	v := 0
	for i := 1; i <= 3; i++ {
		if slices.Equal(n.Capabilities, nodeidentity.Capabilities(i)) {
			v = i
			break
		}
	}
	return contracts.HAInventoryNode{ID: n.ID, Generation: n.Generation, FailureDomain: n.FailureDomain, State: n.State,
		Online: n.Online, LastSeen: n.LastSeen, Capabilities: append([]string{}, n.Capabilities...), CapabilityVersion: v}
}

func (s *Service) sources(ctx context.Context) ([]contracts.HASource, error) {
	out := []contracts.HASource{}
	if s.listProjects == nil {
		return out, nil
	}
	ps, err := s.listProjects(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		d := p.Deployment
		if d.Mode == contracts.DeploymentModeStandalone && d.Generation == 1 && nodeidentity.ValidName(d.NodeID) {
			out = append(out, contracts.HASource{ID: p.ID, Slug: p.Slug, Revision: p.ConfigurationRevision})
		}
	}
	return out, nil
}

func (s *Service) Inventory(ctx context.Context) (contracts.HAInventory, error) {
	var out contracts.HAInventory
	list, err := s.agents.List(ctx)
	if err != nil {
		return out, err
	}
	out.Nodes = []contracts.HAInventoryNode{}
	for _, n := range list {
		out.Nodes = append(out.Nodes, inventoryNode(n))
	}
	out.MinPort, out.MaxPort = s.agents.PortRange()
	out.AppServices, _, _ = appServiceSettings()
	out.Example = Example(min(out.MinPort, 65532))
	out.Sources, err = s.sources(ctx)
	return out, err
}

func (s *Service) recovery(ctx context.Context, e *evaluation) {
	p := e.plan
	if p.SourceProjectID == "" || p.RecoveryPointID == "" {
		e.block("recovery_missing", "Select a verified local recovery point to evaluate the migration source.")
		return
	}
	sources, err := s.sources(ctx)
	idx := slices.IndexFunc(sources, func(v contracts.HASource) bool { return v.ID == p.SourceProjectID })
	if err != nil || idx < 0 || s.history == nil {
		e.block("source_unavailable", "The selected source is unavailable. Refresh inventory and choose it again.")
		return
	}
	src := sources[idx]
	h, err := s.history(ctx, src.ID)
	if err != nil || !h.Enabled || h.Reason != "ready" {
		e.block("repository", "Confirm the source database and its backup repository are available.")
		return
	}
	for _, j := range h.Jobs {
		if j.OperationID != p.RecoveryPointID || j.Status != contracts.OperationSucceeded || j.Backup == nil || j.Scope != contracts.BackupScopeLocal {
			continue
		}
		b := j.Backup
		req := contracts.DatabaseBackupRequest{BackupID: j.OperationID, ProjectID: src.ID, Slug: src.Slug, Revision: src.Revision, Scope: j.Scope, CoordinateStorage: j.CoordinateStorage}
		if b.Validate(req) != nil || b.CreatedAt.After(time.Now()) {
			break
		}
		e.report.Recovery = &contracts.HARecoveryCheck{BackupID: b.BackupID, CreatedAt: b.CreatedAt, Revision: b.Revision, PostgresVersion: b.PostgresVersion, TemplateSHA256: b.TemplateSHA256, ImageID: b.ImageID}
		return
	}
	e.block("recovery_invalid", "Choose a verified local point in the latest 50 jobs for this source and its current configuration revision. A database-only backup is insufficient.")
}

func (s *Service) Check(ctx context.Context, p contracts.HAPreflightPlan) (contracts.HAPreflightReport, error) {
	var empty contracts.HAPreflightReport
	if !validPlan(p) {
		return empty, ErrInvalid
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return empty, ErrBusy
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	e := evaluation{plan: p}
	e.report.Issues = []contracts.HAProblem{}
	e.report.Members = []contracts.HAMemberCheck{}
	e.report.DomainLoss = []contracts.HADomainLoss{}
	e.report.ReleaseBlockers = []contracts.HAProblem{
		{Code: "recovery_drill", Message: "Verify off-host recovery of data, objects, identities, secrets, TLS and routes in isolation."},
		{Code: "role_fencing", Message: "Validate single-writer routing, quorum, fencing and failover with Manager offline on independent hosts."},
		{Code: "load_trial", Message: "Verify pinned images, shared artifacts, live endpoints and peak load during rollout and domain loss on the target hosts."},
	}
	e.policies()
	list, err := s.agents.List(ctx)
	if err != nil {
		return empty, err
	}
	var results [3]contracts.HAMemberCheck
	var issues [3][]contracts.HAProblem
	seenHosts := map[netip.Addr]bool{}
	seenIDs := map[string]bool{}
	var wg sync.WaitGroup
	for i, m := range p.Members {
		if m.NodeID == "" {
			e.block("empty_seat", "Choose an enrolled node for seat %c.", 'A'+i)
			continue
		}
		if seenIDs[m.NodeID] {
			e.block("duplicate_node", "%s is assigned to more than one seat.", m.NodeID)
			continue
		}
		seenIDs[m.NodeID] = true
		idx := slices.IndexFunc(list, func(n nodes.Status) bool { return n.ID == m.NodeID })
		if idx < 0 || list[idx].Generation != m.Generation {
			e.block("node_changed", "%s is missing or its credentials changed. Refresh inventory and select it again.", m.NodeID)
			continue
		}
		n := list[idx]
		member := contracts.HAMemberCheck{HAInventoryNode: inventoryNode(n), FreePorts: []int{}}
		results[i] = member
		addr, err := nodeidentity.PrivateAddress(n.Address)
		if err != nil || !nodeidentity.ValidName(n.FailureDomain) || seenHosts[addr.Addr()] {
			e.block("node_identity", "%s has an invalid identity or shares an Agent IP with a selected node.", n.ID)
			continue
		}
		seenHosts[addr.Addr()] = true
		e.domains[i] = n.FailureDomain
		if n.State != "active" || !n.Online {
			e.block("node_offline", "%s has no fresh active heartbeat.", n.ID)
			continue
		}
		if member.CapabilityVersion < 2 || (m.HTTP && p.Ingress.TLS == "managed" && member.CapabilityVersion < 3) {
			e.block("node_capabilities", "%s requires project runtime support and managed TLS on any Manager-managed HTTPS ingress.", n.ID)
			continue
		}
		wg.Go(func() {
			probeCtx, stop := context.WithTimeout(ctx, 7*time.Second)
			defer stop()
			results[i], issues[i] = s.probe(probeCtx, member, m, p)
		})
	}
	wg.Go(func() { s.recovery(ctx, &e) })
	wg.Wait()
	// A credential can rotate while a different member is responding.
	latest, err := s.agents.List(ctx)
	if err != nil {
		return empty, err
	}
	var digest string
	for i, m := range results {
		if m.ID == "" {
			continue
		}
		e.report.Issues = append(e.report.Issues, issues[i]...)
		if m.Usable {
			stable := slices.ContainsFunc(latest, func(n nodes.Status) bool {
				return n.ID == m.ID && n.Generation == m.Generation && n.State == "active" && n.Online && n.FailureDomain == m.FailureDomain && slices.Equal(n.Capabilities, m.Capabilities)
			})
			if !stable {
				m.Usable = false
				e.block("node_changed", "%s changed while checks were running. Refresh inventory and select it again.", m.ID)
			}
		}
		if m.AgentSHA256 != "" {
			if digest != "" && digest != m.AgentSHA256 {
				e.block("build_mismatch", "%s runs a different Agent binary. Pin the same build across all seats.", m.ID)
			}
			if digest == "" {
				digest = m.AgentSHA256
			}
		}
		e.usable[i] = m.Usable
		e.report.Members = append(e.report.Members, m)
	}
	e.capacity()
	for i, m := range results {
		if r := m.Resources; r != nil {
			e.report.CapacityBySeat[i].Resources = &contracts.HASeatSpare{
				CPUMilliSpare:  int64(math.Floor(float64(r.CPUCores)*(100-r.CPUPercent)*10)) - int64(p.Budget.FreeCores)*1000,
				MemoryMiBSpare: int64((r.MemoryTotalBytes-r.MemoryUsedBytes)>>20) - int64(p.Budget.FreeMemoryGiB)*1024,
				DiskGiBSpare:   int64((r.DiskTotalBytes-r.DiskUsedBytes)>>30) - int64(p.Budget.FreeDiskGiB),
			}
		}
	}
	e.report.CheckedAt = time.Now().UTC()
	return e.report, nil
}

func (s *Service) probe(ctx context.Context, m contracts.HAMemberCheck, seat contracts.HASeat, p contracts.HAPreflightPlan) (contracts.HAMemberCheck, []contracts.HAProblem) {
	var result evaluation
	b, err := s.agents.AgentBuild(ctx, m.ID, m.Generation)
	if err != nil || !nodeidentity.ValidFingerprint(b.SHA256) || !slices.Equal(b.Capabilities, m.Capabilities) {
		result.block("build_unknown", "%s could not confirm its binary digest and current capabilities. Check its connection and Agent version.", m.ID)
	} else {
		m.AgentSHA256 = b.SHA256
	}
	r, err := s.agents.Resources(ctx, m.ID, m.Generation)
	age := time.Since(r.CollectedAt)
	if err != nil || age < -5*time.Second || age >= 45*time.Second || r.CPUCores < 1 || r.CPUCores > 1<<30 || math.IsNaN(r.CPUPercent) || r.CPUPercent < 0 || r.CPUPercent > 100 ||
		r.MemoryTotalBytes == 0 || r.MemoryTotalBytes < r.MemoryUsedBytes || r.DiskTotalBytes == 0 || r.DiskTotalBytes < r.DiskUsedBytes {
		result.block("resources_unknown", "%s returned no recent, valid host resource sample.", m.ID)
	} else {
		m.Resources = &r
		if float64(r.CPUCores)*(100-r.CPUPercent) < float64(p.Budget.FreeCores)*100 {
			result.block("cpu", "%s has insufficient idle CPU for the planned peak.", m.ID)
		}
		if (r.MemoryTotalBytes-r.MemoryUsedBytes)>>30 < uint64(p.Budget.FreeMemoryGiB) {
			result.block("memory", "%s has insufficient free memory for the planned peak.", m.ID)
		}
		if (r.DiskTotalBytes-r.DiskUsedBytes)>>30 < uint64(p.Budget.FreeDiskGiB) {
			result.block("disk", "%s has insufficient free disk for the planned peak.", m.ID)
		}
	}
	i := p.Ingress
	var ports []int
	if seat.HTTP {
		ports = append(ports, i.HTTPPort)
	}
	if seat.SQL {
		ports = append(ports, i.SessionPort, i.TransactionPort)
	}
	if seat.Writer {
		ports = append(ports, i.WriterPort)
	}
	lo, hi := s.agents.PortRange()
	for k, port := range ports {
		if port < lo || port > hi || slices.Contains(ports[:k], port) {
			result.block("port_conflict", "%s has a repeated or out-of-range listener port %d.", m.ID, port)
			continue
		}
		ok, err := s.agents.PlanningPort(ctx, m.ID, m.Generation, port)
		switch {
		case err != nil:
			result.block("port_unknown", "%s could not verify port %d.", m.ID, port)
		case !ok:
			result.block("port_busy", "%s port %d is in use or reserved.", m.ID, port)
		default:
			m.FreePorts = append(m.FreePorts, port)
		}
	}
	m.Usable = len(result.report.Issues) == 0
	return m, result.report.Issues
}
