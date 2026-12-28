package hapreflight

import (
	"context"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type dcsInputs struct {
	server     contracts.HAServer
	allocation contracts.HAAllocation
	workspace  contracts.HAWorkspace
	trust      contracts.HATrust
}

func (s Reservations) dcsInputs(ctx context.Context, d contracts.HADCS) (dcsInputs, error) {
	var x dcsInputs
	var err error
	if x.server, err = s.Store.HAServer(ctx, d.ServerID); err != nil {
		return x, err
	}
	if x.allocation, err = s.Store.HAAllocation(ctx, d.ServerID); err != nil {
		return x, err
	}
	if x.workspace, err = s.Store.HAWorkspace(ctx, d.WorkspaceID); err != nil {
		return x, err
	}
	if x.trust, err = s.Store.HATrust(ctx, d.TrustID); err != nil {
		return x, err
	}
	if x.server.ManifestSHA256 != d.ManifestSHA256 || x.workspace.ServerID != d.ServerID || x.trust.ServerID != d.ServerID || x.workspace.ManifestSHA256 != d.ManifestSHA256 || x.trust.ManifestSHA256 != d.ManifestSHA256 {
		return x, store.ErrHAConflict
	}
	return x, nil
}
