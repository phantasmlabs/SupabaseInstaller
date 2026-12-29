package nodeapi

import (
	"context"
	"net/http"
	"os"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgseed"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
)

const HASeedPath = "/internal/v1/node/ha/seed"
const HASeedSystemHeader = "X-HA-Postgres-System-ID"

// Bind the observed system identifier to the nonce and exact request.
func HASeedReceipt(systemID, challenge string, capabilities []string, body []byte) string {
	return receipt("seed/"+systemID, challenge, capabilities, body)
}

func seedEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	req, ok := contracts.DecodeHASeedRequest(body, time.Now())
	d := req.DCS
	if !ok || d.Workspace.NodeID != id || d.Workspace.Generation != generation {
		w.WriteHeader(400)
		return
	}
	image := os.Getenv("NODE_HA_SEED_IMAGE")
	etcd := os.Getenv("NODE_HA_ETCD_IMAGE")
	if image == "" || etcd == "" {
		w.WriteHeader(404)
		return
	}
	var systemID string
	// Check the exact live DCS operation under its two existing pins. An old
	// request must never initialize a database after a stop or replacement.
	err := haworkspace.WithDCS(ctx, root, d.Workspace, "check", d.ID, func() error {
		return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
			if err := (hadcs.Runner{Image: etcd}).Apply(ctx, root, d); err != nil {
				return err
			}
			runner := hapgseed.Runner{Image: image, Root: root}
			if req.Action == "initialize" {
				probe := req
				probe.Action, probe.Password, probe.JWTSecret = "probe", "", ""
				if _, err := runner.Apply(ctx, probe); err != nil {
					return err
				}
			}
			first, err := haworkspace.ClaimSeed(root, req, image)
			if err != nil {
				return err
			}
			if !first && req.Action == "initialize" {
				req.Action, req.Password, req.JWTSecret = "check", "", ""
			}
			systemID, err = runner.Apply(ctx, req)
			return err
		})
	})
	if err != nil || ctx.Err() != nil || req.Action != "probe" && !contracts.ValidPGSystemID(systemID) || req.Action == "probe" && systemID != "" {
		w.WriteHeader(409)
		return
	}
	if systemID != "" {
		w.Header().Set(HASeedSystemHeader, systemID)
	}
	w.Header().Set(HAReceiptHeader, HASeedReceipt(systemID, challenge, capabilities, body))
	w.WriteHeader(http.StatusNoContent)
}
