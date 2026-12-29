package nodeapi

import (
	"context"
	"net/http"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hatruststore"
)

const HATrustRotationPath = "/internal/v1/node/ha/trust/rotation"
const HATrustRotationHeader = "X-HA-Trust-Overlap"

func HATrustRotationReceipt(digest, challenge string, capabilities []string, body []byte) string {
	return receipt("trust-rotation/"+digest, challenge, capabilities, body)
}

func rotationEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string) {
	r, ok := contracts.DecodeHATrustRotationRequest(body, time.Now())
	if !ok || r.Current.NodeID != id || r.Current.Generation != generation {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithDeadline(ctx, r.Current.ExpiresAt)
	defer cancel()
	digest := r.Digest
	var err error
	if r.Action == "stage" {
		digest, err = hatruststore.StageRotation(ctx, root, r.Current, r.Next)
	} else {
		_, err = hatruststore.CheckRotation(ctx, root, r.Current, r.Next, digest)
	}
	if err != nil || ctx.Err() != nil {
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.Header().Set(HATrustRotationHeader, digest)
	w.Header().Set(HAReceiptHeader, HATrustRotationReceipt(digest, challenge, capabilities, body))
	w.WriteHeader(http.StatusNoContent)
}
