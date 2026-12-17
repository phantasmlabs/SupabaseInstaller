package nodes

import (
	"context"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

// InventorySource reads managed nodes without exposing credentials. Observations
// must be ordered by ID and require no live probe. Resources must check the
// requested generation and must not substitute a different host.
type InventorySource interface {
	Observations(context.Context) ([]Observation, error)
	Resources(context.Context, string, int64) (contracts.HostResources, error)
}

// Observation contains raw registration and heartbeat data. The service
// computes expiration and freshness with the same clock for all sources.
type Observation struct {
	Registration
	Generation          int64
	State               string
	Capabilities        []string
	LastSeen, ExpiresAt time.Time
}

type managedInventory struct{ service *Service }

func (m managedInventory) Observations(ctx context.Context) ([]Observation, error) {
	nodes, err := m.service.db.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Observation, len(nodes))
	for i, n := range nodes {
		out[i] = Observation{
			Registration: Registration{ID: n.ID, Address: n.Address, FailureDomain: n.FailureDomain, Fingerprint: n.Fingerprint},
			Generation:   n.Generation, State: n.State, Capabilities: n.Capabilities,
			LastSeen: n.LastSeen, ExpiresAt: n.ExpiresAt,
		}
	}
	return out, nil
}

func (m managedInventory) Resources(ctx context.Context, id string, generation int64) (contracts.HostResources, error) {
	var result contracts.HostResources
	if err := (probe{m.service, id, generation}).get(ctx, nodeidentity.ResourcesPath, &result); err != nil {
		return contracts.HostResources{}, err
	}
	return result, nil
}
