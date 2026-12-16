package nodes

import (
	"context"

	"supabase-manager/internal/nodeidentity"
)

func (s *Service) PortRange() (int, int) { return s.minPort, s.maxPort }

// PlanningPort checks both durable reservations (including pending edits)
// and the selected host. It never reserves a port or uses a local probe.
func (s *Service) PlanningPort(ctx context.Context, id string, generation int64, port int) (bool, error) {
	if id == "local" || !nodeidentity.ValidName(id) || generation < 1 || port < s.minPort || port > s.maxPort {
		return false, ErrInvalid
	}
	used, err := s.db.PortInUseOnNode(ctx, id, port)
	if err != nil || used {
		return false, err
	}
	return s.PortProbe(id, generation).AvailableContext(ctx, port)
}

func (s *Service) AgentBuild(ctx context.Context, id string, generation int64) (nodeidentity.AgentBuild, error) {
	var b nodeidentity.AgentBuild
	if err := (probe{s, id, generation}).get(ctx, nodeidentity.BuildPath, &b); err != nil {
		return nodeidentity.AgentBuild{}, err
	}
	if !nodeidentity.ValidFingerprint(b.SHA256) {
		return nodeidentity.AgentBuild{}, nodeidentity.ErrIdentity
	}
	return b, nil
}
