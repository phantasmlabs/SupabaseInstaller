package nodeapi

import (
	"context"
	"os"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
)

func withAppDatabase(ctx context.Context, root string, q contracts.HAAppRequest, apply func() error) error {
	d := q.DCS
	ws := d.Workspace
	node := ".ha-work-" + ws.NodeID
	etcd := os.Getenv("NODE_HA_ETCD_IMAGE")
	pin := contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: d, Action: "check"}
	if ws.Seat == "A" {
		pin.Action = "export"
	}
	_, op, dbProof := standbyPin(pin)
	return haworkspace.WithDCS(ctx, root, ws, "check", d.ID, func() error {
		return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
			if err := (hadcs.Runner{Image: etcd}).Apply(ctx, root, d); err != nil {
				return err
			}
			return haagentfs.WithPrimary(ctx, root, node, ws.ID, "check", op, dbProof[:], apply)
		})
	})
}

func appsEnabled() bool {
	return os.Getenv("NODE_HA_APPS") == "1" && writerEnabled() && os.Getenv("NODE_HA_ETCD_IMAGE") != "" && os.Getenv("NODE_HA_STANDBY_IMAGE") != ""
}
