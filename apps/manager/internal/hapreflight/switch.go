package hapreflight

import (
	"context"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

// Bind each operation to the two exact replica runs on the same manifest.
func (s Reservations) replicaRuns(ctx context.Context, p contracts.HAPrimary, server contracts.HAServer) ([2]string, error) {
	var ids [2]string
	rows, err := s.Store.HAStandbys(ctx)
	if err != nil {
		return ids, err
	}
	for _, b := range rows {
		if b.PrimaryID != p.ID {
			continue
		}
		if b.State != "running" || b.SeedID != p.SeedID || b.SystemID != p.SystemID || b.ServerID != p.ServerID || b.DCSID != p.DCSID || b.ManifestSHA256 != p.ManifestSHA256 || b.WorkspaceID != p.WorkspaceID || b.Seat != "B" && b.Seat != "C" {
			return ids, store.ErrHAConflict
		}
		i := b.Seat[0] - 'A'
		if ids[i-1] != "" || server.Members[i].NodeID != b.NodeID {
			return ids, store.ErrHAConflict
		}
		ids[i-1] = b.ID
	}
	if ids[0] == "" || ids[1] == "" {
		return ids, store.ErrHAConflict
	}
	return ids, nil
}
