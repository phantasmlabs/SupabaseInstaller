// Package hapreflight provides read-only planning and separate, explicit
// reservations and secret-free file staging. It never deploys a project.
package hapreflight

import (
	"fmt"
	"slices"
	"strings"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

// Example has empty seats and DNS names. The values demonstrate the model,
// not workload measurements or a production sizing recommendation.
func Example(firstPort int) contracts.HAPreflightPlan {
	p := contracts.HAPreflightPlan{
		Mode: contracts.DeploymentModeHA, Replication: "strict_sync", Storage: "shared",
		Ingress: contracts.HAIngress{HTTPPort: firstPort, SessionPort: firstPort + 1, TransactionPort: firstPort + 2, WriterPort: firstPort + 3,
			TLS: "external", Applications: "writer", Management: "writer", Session: "writer", Transaction: "writer", Direct: "disabled"},
		Budget: contracts.HABudget{MaxConnections: 250, PoolerInternal: 5, PoolerClients: 100, ExternalClients: 100,
			Realtime: 5, OtherDirect: 10, Reconnect: 15, Operations: 10, FreeCores: 2, FreeMemoryGiB: 4, FreeDiskGiB: 50},
	}
	for i := range p.Members {
		p.Members[i] = contracts.HASeat{HTTP: true, SQL: true, Writer: true}
	}
	for _, row := range []struct {
		name, path string
		pool       int
	}{
		{"gateway", "none", 0}, {"postgrest", "direct", 10}, {"auth", "direct", 8}, {"storage", "direct", 6},
		{"functions", "pooler", 8}, {"supavisor", "direct", 20},
	} {
		p.Services = append(p.Services, contracts.HAServicePlan{Name: row.name, Replicas: [3]int{1, 1, 1}, MinimumReady: 2, Surge: 1, Path: row.path, Pool: row.pool})
	}
	return p
}

func validPlan(p contracts.HAPreflightPlan) bool {
	if p.Mode != contracts.DeploymentModeHA || (p.Replication != "async" && p.Replication != "strict_sync") ||
		(p.Storage != "shared" && p.Storage != "local") || (p.SourceProjectID != "" && !contracts.ValidBackupID(p.SourceProjectID)) ||
		(p.RecoveryPointID != "" && (!contracts.ValidBackupID(p.RecoveryPointID) || p.SourceProjectID == "")) {
		return false
	}
	for _, m := range p.Members {
		if m.NodeID == "" && m.Generation == 0 {
			continue
		}
		if !nodeidentity.ValidName(m.NodeID) || m.NodeID == contracts.LocalNodeID || m.Generation < 1 || m.Generation > (1<<53)-1 {
			return false
		}
	}
	i := p.Ingress
	if (i.TLS != "external" && i.TLS != "managed") || len(i.HTTPHost) > 253 || len(i.SQLHost) > 253 || len(i.WriterHost) > 253 {
		return false
	}
	for _, port := range []int{i.HTTPPort, i.SessionPort, i.TransactionPort, i.WriterPort} {
		if port < 1 || port > 65535 {
			return false
		}
	}
	for _, route := range []string{i.Applications, i.Management, i.Session, i.Transaction} {
		if route != "writer" && route != "member" {
			return false
		}
	}
	if i.Direct != "disabled" && i.Direct != "writer" && i.Direct != "member" {
		return false
	}
	b := p.Budget
	for _, n := range []int{b.MaxConnections, b.PoolerInternal, b.PoolerClients, b.Realtime, b.FreeCores, b.FreeDiskGiB, b.FreeMemoryGiB} {
		if n < 1 || n > 100000 {
			return false
		}
	}
	for _, n := range []int{b.ExternalClients, b.OtherDirect, b.DirectClients, b.Operations, b.Reconnect} {
		if n < 0 || n > 100000 {
			return false
		}
	}
	// Bounds keep even the worst case sum within a signed 32-bit integer.
	required := []string{"gateway", "postgrest", "auth", "storage", "functions", "supavisor"}
	if len(p.Services) != len(required) {
		return false
	}
	for _, s := range p.Services {
		idx := slices.Index(required, s.Name)
		if idx < 0 || s.MinimumReady < 1 || s.MinimumReady > 300 || s.Surge < 0 || s.Surge > 100 || s.Pool < 0 || s.Pool > 100000 {
			return false
		}
		required = slices.Delete(required, idx, idx+1)
		for _, count := range s.Replicas {
			if count < 0 || count > 100 {
				return false
			}
		}
		if s.Name == "gateway" {
			if s.Path != "none" || s.Pool != 0 {
				return false
			}
		} else if (s.Path != "direct" && s.Path != "pooler") || (s.Name == "supavisor" && s.Path != "direct") || s.Pool == 0 {
			return false
		}
	}
	return true
}

type evaluation struct {
	plan    contracts.HAPreflightPlan
	report  contracts.HAPreflightReport
	domains [3]string
	usable  [3]bool
}

func (e *evaluation) block(code, format string, args ...any) {
	e.report.Issues = append(e.report.Issues, contracts.HAProblem{Code: code, Message: fmt.Sprintf(format, args...)})
}

func (e *evaluation) policies() {
	e.appPolicies()
	p, i, b := e.plan, e.plan.Ingress, e.plan.Budget
	for _, endpoint := range []struct{ name, host string }{{"HTTP/WebSocket", i.HTTPHost}, {"SQL", i.SQLHost}, {"writer", i.WriterHost}} {
		if !contracts.ValidHAHost(endpoint.host) {
			e.block("endpoint", "Enter a stable DNS name for the %s endpoint. Do not use a host IP or URL.", endpoint.name)
		}
	}
	for _, route := range []struct{ name, target string }{{"Application", i.Applications}, {"Management SQL", i.Management}, {"Session pool", i.Session}, {"Transaction pool", i.Transaction}, {"Direct SQL", i.Direct}} {
		if route.target == "member" {
			e.block("write_bypass", "%s traffic bypasses the primary-only writer endpoint.", route.name)
		}
	}
	if (i.Direct == "disabled") != (b.DirectClients == 0) {
		e.block("direct_budget", "Reserve direct SQL connections exactly when direct access is enabled.")
	}
	if p.Replication == "async" && p.RequireZeroLoss {
		e.block("async_loss", "Asynchronous replication can lose acknowledged writes. Revisit your loss tolerance or replication policy.")
	}
	if p.Replication == "strict_sync" && !p.AllowWritePause {
		e.block("sync_pause", "Strict synchronous replication can pause writes without an eligible standby. Confirm the application can wait.")
	}
	if p.Storage != "shared" {
		e.block("shared_storage", "Move file-based Storage to a shared object backend with independent redundancy.")
	}
	if !sufficientReserves(b.Operations, b.Reconnect) {
		e.block("reserves", "Reserve at least 10 operations connections and a positive reconnect allowance.")
	}
}

func sufficientReserves(operations, reconnect int) bool {
	return operations >= 10 && reconnect > 0
}

func reconnectWaves(peak, batch int) int {
	if peak <= 0 || batch <= 0 {
		return 0
	}
	return 1 + (peak-1)/batch
}

// Never credit rollout surge as serving capacity. Count the connection cost
// of all old and new replicas, even on a seat that is currently unavailable.
func (e *evaluation) capacity() {
	p, b := e.plan, e.plan.Budget
	c := contracts.HAConnections{Limit: b.MaxConnections, Steady: b.Realtime + b.OtherDirect + b.DirectClients, Operations: b.Operations,
		Reconnect: b.Reconnect, PoolClients: b.ExternalClients}
	seats := make([]contracts.HASeatCapacity, 3)
	for i, m := range p.Members {
		seats[i] = contracts.HASeatCapacity{Seat: string(rune('A' + i)), NodeID: m.NodeID, Usable: e.usable[i]}
	}
	e.report.CapacityBySeat = seats
	var domains []string
	for _, d := range e.domains {
		if d != "" && !slices.Contains(domains, d) {
			domains = append(domains, d)
		}
	}
	if len(domains) != 3 {
		e.block("domains", "Choose three different nodes in three independent failure domains for one primary and two standbys.")
	}
	// A listener without a local upstream cannot carry that role's traffic.
	for _, s := range p.Services {
		for i, count := range s.Replicas {
			if count == 0 && ((s.Name == "gateway" && p.Members[i].HTTP) || (s.Name == "supavisor" && p.Members[i].SQL)) {
				e.block("ingress_replica", "Seat %c needs a %s replica for its ingress role.", 'A'+i, s.Name)
				if s.Name == "gateway" {
					p.Members[i].HTTP = false
				} else {
					p.Members[i].SQL = false
				}
			}
		}
	}
	var http, sql, writer int
	for i, m := range p.Members {
		if !e.usable[i] {
			continue
		}
		if m.HTTP {
			http++
		}
		if m.SQL {
			sql++
		}
		if m.Writer {
			writer++
		}
	}
	if http < 2 || sql < 2 || writer < 2 {
		e.block("ingress_redundancy", "Provide two or more usable HTTP, SQL and writer endpoints each. Found %d HTTP, %d SQL and %d writer.", http, sql, writer)
	}
	for _, s := range p.Services {
		check := contracts.HAServiceCheck{Name: s.Name, MinimumReady: s.MinimumReady, Surge: s.Surge}
		for i, count := range s.Replicas {
			check.Planned += count
			if e.usable[i] {
				check.Usable += count
			}
		}
		perReplica := s.Pool
		if s.Name == "supavisor" {
			perReplica += b.PoolerInternal
			c.PoolCapacity = b.PoolerClients * check.Usable
		}
		for i, count := range s.Replicas {
			seats[i].Replicas += count
			if s.Path == "pooler" {
				seats[i].PoolClients += count * s.Pool
			} else {
				seats[i].Backend += count * perReplica
			}
			if s.Name == "supavisor" && e.usable[i] {
				seats[i].PoolCapacity = count * b.PoolerClients
			}
		}
		if s.Path == "pooler" {
			check.PoolClients = (check.Planned + s.Surge) * s.Pool
			c.PoolClients += check.PoolClients
		} else {
			check.Backend = (check.Planned + s.Surge) * perReplica
			c.Steady += check.Planned * perReplica
			c.Overlap += s.Surge * perReplica
		}
		check.OneLossMargin = max(0, check.Usable-1) - s.MinimumReady
		if check.OneLossMargin < 0 {
			e.block("replica_loss", "%s falls %d replica(s) below its target after losing one serving replica.", s.Name, -check.OneLossMargin)
		}
		e.report.Services = append(e.report.Services, check)
	}
	c.Headroom = c.Limit - c.Steady - c.Overlap - c.Operations - c.Reconnect
	if c.Headroom <= 0 {
		e.block("database_budget", "PostgreSQL needs %d slots including rollout and reserves. Increase the limit above this or reduce pool sizes.", c.Limit-c.Headroom)
	}
	if max(0, c.PoolCapacity-b.PoolerClients) < c.PoolClients {
		e.block("pooler_budget", "Supavisor needs %d client slots during rollout. Only %d remain after one replica fails.", c.PoolClients, max(0, c.PoolCapacity-b.PoolerClients))
	}
	e.report.Connections = c
	// Model replacing every writer connection during a rollout. Only the
	// dedicated reconnect reserve may be used, preserving operations and
	// positive headroom. This estimate never changes the admission result.
	peak, batch := c.Steady+c.Overlap, 0
	if c.Headroom > 0 && sufficientReserves(c.Operations, c.Reconnect) {
		batch = min(peak, c.Reconnect)
	}
	e.report.ReconnectPlan = &contracts.HAReconnectPlan{
		BackendPeak: peak, BackendBatch: batch, BackendWaves: reconnectWaves(peak, batch), PoolPeak: c.PoolClients,
	}
	for _, d := range domains {
		row := contracts.HADomainLoss{Domain: d, ServiceMargins: map[string]int{}}
		for i, m := range p.Members {
			if !e.usable[i] || e.domains[i] == d {
				continue
			}
			row.SurvivingMembers++
			if m.HTTP {
				row.HTTP++
			}
			if m.SQL {
				row.SQL++
			}
			if m.Writer {
				row.Writer++
			}
		}
		if row.SurvivingMembers < 2 {
			e.block("quorum", "Losing %s leaves fewer than two usable database voters.", d)
		}
		if row.HTTP == 0 || row.SQL == 0 || row.Writer == 0 {
			e.block("ingress_loss", "Losing %s removes every endpoint for at least one ingress role.", d)
		}
		var short []string
		for _, s := range p.Services {
			remaining := 0
			for i, n := range s.Replicas {
				if e.usable[i] && e.domains[i] != d {
					remaining += n
				}
			}
			row.ServiceMargins[s.Name] = remaining - s.MinimumReady
			if remaining < s.MinimumReady {
				short = append(short, s.Name)
			}
			if s.Name == "supavisor" {
				capacity := remaining * b.PoolerClients
				row.PoolMargin = capacity - c.PoolClients
				slots := 0
				if row.SurvivingMembers >= 2 && row.SQL > 0 && row.Writer > 0 {
					slots = min(c.PoolClients, max(0, row.PoolMargin))
				}
				row.PoolReconnect = &contracts.HAPoolReconnect{
					SurvivingCapacity: capacity, OverlapSlots: slots, Waves: reconnectWaves(c.PoolClients, slots),
				}
			}
		}
		if len(short) > 0 {
			e.block("domain_capacity", "Losing %s leaves too few serving replicas for %s.", d, strings.Join(short, ", "))
		}
		if row.PoolMargin < 0 {
			e.block("pooler_loss", "Losing %s leaves a deficit of %d Supavisor client slots.", d, -row.PoolMargin)
		}
		e.report.DomainLoss = append(e.report.DomainLoss, row)
	}
}
