package hapreflight

import (
	"supabase-manager/internal/contracts"
)

func workspaceRequest(server contracts.HAServer, a contracts.HAAllocation, w contracts.HAWorkspace, i int, action string) contracts.HAWorkspaceRequest {
	m := server.Members[i]
	return contracts.HAWorkspaceRequest{ID: w.ID, ServerID: server.ID, Scope: server.Scope, ManifestSHA256: w.ManifestSHA256,
		Seat: m.Seat, NodeID: m.NodeID, Generation: m.Generation, Action: action, SHA256: w.Members[i].SHA256,
		Replication: a.Plan.Replication, MaxConnections: a.Plan.Budget.MaxConnections, Placements: placements(a.Plan)}
}
