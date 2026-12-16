package nodeapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

const HAPrimaryPath = "/internal/v1/node/ha/primary"

func HAPrimaryReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("primary", challenge, capabilities, body)
}
func primaryProof(q contracts.HAPrimaryRequest) [32]byte {
	q.Password, q.Action, q.DCS.Action = "", "", "check"
	b, _ := json.Marshal(q)
	return sha256.Sum256(b)
}
func primaryEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	q, ok := contracts.DecodeHAPrimaryRequest(body, time.Now())
	d := q.DCS
	ws := d.Workspace
	if !ok || ws.NodeID != id || ws.Generation != generation {
		w.WriteHeader(400)
		return
	}
	runner := hapgprimary.Runner{WriterAccess: writerEnabled(), Root: root, SeedImage: os.Getenv("NODE_HA_SEED_IMAGE"), Image: os.Getenv("NODE_HA_PRIMARY_IMAGE")}
	etcd := os.Getenv("NODE_HA_ETCD_IMAGE")
	if runner.SeedImage == "" || (q.Action != "stop" && (runner.Image == "" || etcd == "")) {
		w.WriteHeader(404)
		return
	}
	// Bind the run to immutable identities, never to a credential or action.
	proof := primaryProof(q)
	apply := func() error {
		return haagentfs.WithPrimary(ctx, root, ".ha-work-"+ws.NodeID, ws.ID, q.Action, q.ID, proof[:], func() error {
			return runner.Apply(ctx, q)
		})
	}
	var err error
	if q.Action == "stop" {
		// Shutdown cannot depend on a healthy quorum or unexpired certificates.
		err = apply()
	} else {
		err = haworkspace.WithDCS(ctx, root, ws, "check", d.ID, func() error {
			return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
				if err := (hadcs.Runner{Image: etcd}).Apply(ctx, root, d); err != nil {
					return err
				}
				if _, err := haworkspace.ClaimSeed(root, contracts.HASeedRequest{ID: q.SeedID, DCS: d, Action: "check"}, runner.SeedImage); err != nil {
					return err
				}
				return apply()
			})
		})
	}
	if err != nil || ctx.Err() != nil {
		w.WriteHeader(409)
		return
	}
	w.Header().Set(HAReceiptHeader, HAPrimaryReceipt(challenge, capabilities, body))
	w.WriteHeader(204)
}
