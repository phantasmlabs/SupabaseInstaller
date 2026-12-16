package nodeapi

import (
	"context"
	"net/http"
	"os"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
)

const HAPurgePath = "/internal/v1/node/ha/purge"

func HAPurgeReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("purge", challenge, capabilities, body)
}

func purgeEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	q, ok := contracts.DecodeHAPurgeRequest(body)
	if !ok || q.Workspace.NodeID != id || q.Workspace.Generation != generation {
		w.WriteHeader(400)
		return
	}
	runner := hapgprimary.Runner{Root: root, SeedImage: os.Getenv("NODE_HA_SEED_IMAGE")}
	if runner.Purge(ctx, q) != nil || ctx.Err() != nil {
		w.WriteHeader(409)
		return
	}
	w.Header().Set(HAReceiptHeader, HAPurgeReceipt(challenge, capabilities, body))
	w.WriteHeader(http.StatusNoContent)
}
