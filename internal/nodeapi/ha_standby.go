package nodeapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

const HAStandbyPath = "/internal/v1/node/ha/standby"
const HAStandbyKeyHeader = "X-HA-Standby-Key"

func HAStandbyReceipt(key []byte, challenge string, capabilities []string, body []byte) string {
	digest := sha256.Sum256(key)
	return receipt("standby/"+hex.EncodeToString(digest[:]), challenge, capabilities, body)
}

// One database process per seat. A key export must acquire the existing
// primary pin, while each standby uses its own workspace's database pin.
func standbyPin(q contracts.HAStandbyRequest) (string, string, [32]byte) {
	if q.Action == "export" {
		p := contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS}
		return "check", p.ID, primaryProof(p)
	}
	q.Password, q.RootKey, q.DCS.Action = "", nil, "check"
	action := q.Action
	q.Action = ""
	b, _ := json.Marshal(q)
	return action, q.ID, sha256.Sum256(b)
}

func standbyEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	q, ok := contracts.DecodeHAStandbyRequest(body, time.Now())
	defer clear(q.RootKey)
	d := q.DCS
	ws := d.Workspace
	if !ok || ws.NodeID != id || ws.Generation != generation {
		w.WriteHeader(400)
		return
	}
	runner := hapgprimary.Runner{WriterAccess: writerEnabled(), Root: root, Image: os.Getenv("NODE_HA_STANDBY_IMAGE")}
	etcd := os.Getenv("NODE_HA_ETCD_IMAGE")
	if q.Action == "export" {
		runner.SeedImage = os.Getenv("NODE_HA_SEED_IMAGE")
		if runner.SeedImage == "" || runner.Image != os.Getenv("NODE_HA_PRIMARY_IMAGE") {
			w.WriteHeader(404)
			return
		}
	}
	if runner.Image == "" || q.Action != "stop" && etcd == "" {
		w.WriteHeader(404)
		return
	}
	action, op, proof := standbyPin(q)
	var key []byte
	defer func() { clear(key) }()
	apply := func() error {
		return haagentfs.WithPrimary(ctx, root, ".ha-work-"+ws.NodeID, ws.ID, action, op, proof[:], func() error {
			var err error
			key, err = runner.Standby(ctx, q)
			return err
		})
	}
	var err error
	if q.Action == "stop" {
		err = apply()
	} else {
		err = haworkspace.WithDCS(ctx, root, ws, "check", d.ID, func() error {
			return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
				if err := (hadcs.Runner{Image: etcd}).Apply(ctx, root, d); err != nil {
					return err
				}
				if q.Action == "export" {
					if _, err := haworkspace.ClaimSeed(root, contracts.HASeedRequest{ID: q.SeedID, DCS: d, Action: "check"}, runner.SeedImage); err != nil {
						return err
					}
				}
				return apply()
			})
		})
	}
	if err != nil || ctx.Err() != nil || q.Action == "export" && !contracts.ValidHARootKey(key) || q.Action != "export" && len(key) != 0 {
		w.WriteHeader(409)
		return
	}
	if q.Action == "export" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(HAStandbyKeyHeader, base64.StdEncoding.EncodeToString(key))
	}
	w.Header().Set(HAReceiptHeader, HAStandbyReceipt(key, challenge, capabilities, body))
	w.WriteHeader(204)
}
