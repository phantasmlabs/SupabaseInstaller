package hapreflight

import (
	"supabase-manager/internal/contracts"
)

func trustRequest(t contracts.HATrust, server contracts.HAServer, i int, action string) contracts.HATrustRequest {
	m := t.Members[i]
	return contracts.HATrustRequest{ID: t.ID, ServerID: t.ServerID, Scope: server.Scope, ManifestSHA256: t.ManifestSHA256,
		NodeID: m.NodeID, Seat: m.Seat, Generation: server.Members[i].Generation, SHA256: m.SHA256, ExpiresAt: t.ExpiresAt, Action: action}
}
