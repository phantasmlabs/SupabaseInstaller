package nodeapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
	"supabase-manager/internal/hawriter"
	"supabase-manager/internal/nodeidentity"
)

const HAWriterPath = "/internal/v1/node/ha/writer"

func writerEnabled() bool {
	id, ok := strings.CutPrefix(os.Getenv("NODE_HA_WRITER_IMAGE"), "sha256:")
	return ok && nodeidentity.ValidFingerprint(id)
}

func HAWriterReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("writer", challenge, capabilities, body)
}

func writerProof(q contracts.HAWriterRequest) [32]byte {
	// A planned handoff changes the observed leader, not the proxy identity.
	q.Action, q.DCS.Action, q.Leader = "", "check", ""
	raw, _ := json.Marshal(q)
	return sha256.Sum256(raw)
}

func writerEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	q, ok := contracts.DecodeHAWriterRequest(body, time.Now())
	d := q.DCS
	ws := d.Workspace
	if !ok || ws.NodeID != id || ws.Generation != generation {
		w.WriteHeader(400)
		return
	}
	routes, routeErr := CheckWriterRoutes(&q)
	if routeErr != nil {
		w.WriteHeader(409)
		return
	}
	runner := hawriter.Runner{Root: root, Gates: routes, Image: os.Getenv("NODE_HA_WRITER_IMAGE")}
	etcd := os.Getenv("NODE_HA_ETCD_IMAGE")
	if q.Action != "stop" && (runner.Image == "" || etcd == "" || os.Getenv("NODE_HA_STANDBY_IMAGE") == "") {
		w.WriteHeader(404)
		return
	}
	node := ".ha-work-" + ws.NodeID
	proof := writerProof(q)
	locked := func(action string, fn func() error) error {
		apply := func() error { return haagentfs.WithWriter(ctx, root, node, ws.ID, action, q.ID, proof[:], fn) }
		if action == "stop" {
			return apply()
		}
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
	db := hapgprimary.Runner{Root: root, Image: os.Getenv("NODE_HA_STANDBY_IMAGE")}
	verifySQL := func() error { return db.CheckWriter(ctx, q) }
	var err error
	if routes[0].IsValid() && (q.Action == "start" || q.Action == "check") {
		// Waiting for our own gate under the workspace lock would prevent
		// that gate from proving the lease. Only the read-only poll runs
		// outside the lock. A concurrent stop invalidates the final check.
		err = locked(q.Action, func() error { return runner.PrepareGated(ctx, q) })
		check := q
		check.Action = "check"
		if err == nil {
			err = runner.Apply(ctx, check)
		}
		if err == nil {
			err = locked("check", func() error {
				if e := runner.PrepareGated(ctx, check); e != nil {
					return e
				}
				return verifySQL()
			})
		}
	} else {
		err = locked(q.Action, func() error {
			if e := runner.Apply(ctx, q); e != nil {
				return e
			}
			if q.Action == "start" || q.Action == "check" {
				return verifySQL()
			}
			return nil
		})
	}
	if err != nil || ctx.Err() != nil {
		w.WriteHeader(409)
		return
	}
	w.Header().Set(HAReceiptHeader, HAWriterReceipt(challenge, capabilities, body))
	w.WriteHeader(204)
}
