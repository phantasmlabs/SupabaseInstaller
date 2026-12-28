package hapreflight

import (
	"context"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

type ReservationStore interface {
	HAStandbys(context.Context) ([]contracts.HAStandby, error)
	HAPrimaries(context.Context) ([]contracts.HAPrimary, error)
	HAAllocation(context.Context, string) (contracts.HAAllocation, error)
	HAServer(context.Context, string) (contracts.HAServer, error)
	HAWorkspace(context.Context, string) (contracts.HAWorkspace, error)
	HATrust(context.Context, string) (contracts.HATrust, error)
	HAPrimary(context.Context, string) (contracts.HAPrimary, error)
	HADCS(context.Context, string) (contracts.HADCS, error)
}
type Reservations struct {
	Store ReservationStore
	Agent loginReader
}

func placements(p contracts.HAPreflightPlan) [3]haconfig.Placement {
	var result [3]haconfig.Placement
	for i, m := range p.Members {
		result[i] = haconfig.Placement{NodeID: m.NodeID, WriterPort: p.MemberPorts(i)["writer"]}
	}
	return result
}
