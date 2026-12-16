package nodeapi

import (
	"context"
	"net/http"
	"os"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
)

const HASwitchPath = "/internal/v1/node/ha/switch"

func HASwitchReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("switch", challenge, capabilities, body)
}

func switchEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	q, ok := contracts.DecodeHASwitchRequest(body, time.Now())
	d := q.DCS
	ws := d.Workspace
	if !ok || ws.NodeID != id || ws.Generation != generation {
		w.WriteHeader(400)
		return
	}
	runner := hapgprimary.Runner{Root: root, Image: os.Getenv("NODE_HA_STANDBY_IMAGE")}
	etcd := os.Getenv("NODE_HA_ETCD_IMAGE")
	pin := contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: d, Action: "check"}
	if ws.Seat == "A" {
		runner.SeedImage = os.Getenv("NODE_HA_SEED_IMAGE")
		if runner.SeedImage == "" || runner.Image != os.Getenv("NODE_HA_PRIMARY_IMAGE") {
			w.WriteHeader(404)
			return
		}
		pin.Action = "export" // Select A's original primary pin only. No key is exported.
	}
	if runner.Image == "" || etcd == "" {
		w.WriteHeader(404)
		return
	}
	_, op, proof := standbyPin(pin)
	err := haworkspace.WithDCS(ctx, root, ws, "check", d.ID, func() error {
		return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
			if err := (hadcs.Runner{Image: etcd}).Apply(ctx, root, d); err != nil {
				return err
			}
			if ws.Seat == "A" {
				if _, err := haworkspace.ClaimSeed(root, contracts.HASeedRequest{ID: q.SeedID, DCS: d, Action: "check"}, runner.SeedImage); err != nil {
					return err
				}
			}
			node := ".ha-work-" + ws.NodeID
			return haagentfs.WithPrimary(ctx, root, node, ws.ID, "check", op, proof[:], func() error {
				if q.Action == "confirmed" {
					if err := haagentfs.CheckSwitchConfirmed(root, node, ws.ID, q.ID, q.Epoch); err != nil {
						return err
					}
					// Use the same live role and restriction checks without ever
					// sealing or advancing the operation on behalf of Manager.
					q.Action = "ready"
					return runner.Switch(ctx, q)
				}
				if q.Action != "inspect" && q.Action != "ready" {
					if err := haagentfs.ClaimSwitch(root, node, ws.ID, q.ID, q.Epoch, false); err != nil {
						return err
					}
				}
				if err := runner.Switch(ctx, q); err != nil {
					return err
				}
				if q.Action == "ready" {
					return haagentfs.ClaimSwitch(root, node, ws.ID, q.ID, q.Epoch, true)
				}
				return nil
			})
		})
	})
	if err != nil || ctx.Err() != nil {
		w.WriteHeader(409)
		return
	}
	w.Header().Set(HAReceiptHeader, HASwitchReceipt(challenge, capabilities, body))
	w.WriteHeader(204)
}
