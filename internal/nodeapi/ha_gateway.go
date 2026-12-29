package nodeapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/haappgateway"
)

const HAGatewayPath = "/internal/v1/node/ha/gateways"

func HAGatewayReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("gateways", challenge, capabilities, body)
}

func gatewayProof(q contracts.HAGatewayRequest) [32]byte {
	q.App = appBinding(q.App)
	q.Action, q.App.Action = "check", "check"
	raw, _ := json.Marshal(q)
	return sha256.Sum256(raw)
}

type gatewayRuntime interface {
	Apply(context.Context, contracts.HAGatewayRequest) error
}

func dockerGatewayRuntime() gatewayRuntime {
	return haappgateway.Runner{ReadReplicas: readReplicasEnabled()}
}

func gatewayEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string, newRuntime func() gatewayRuntime) {
	q, ok := contracts.DecodeHAGatewayRequest(body, time.Now())
	ws := q.App.DCS.Workspace
	if !ok || ws.NodeID != id || ws.Generation != generation {
		w.WriteHeader(400)
		return
	}
	if q.Action != "stop" && !appsEnabled() {
		w.WriteHeader(404)
		return
	}
	err := applyGateway(ctx, root, q, newRuntime)
	if err != nil || ctx.Err() != nil {
		w.WriteHeader(409)
		return
	}
	w.Header().Set(HAReceiptHeader, HAGatewayReceipt(challenge, capabilities, body))
	w.WriteHeader(204)
}

func applyGateway(ctx context.Context, root string, q contracts.HAGatewayRequest, newRuntime func() gatewayRuntime) error {
	ws := q.App.DCS.Workspace
	node := ".ha-work-" + ws.NodeID
	proof := gatewayProof(q)
	apply := func() error {
		return haagentfs.WithGateway(ctx, root, node, ws.ID, q.Action, q.ID, proof[:], func() error { return newRuntime().Apply(ctx, q) })
	}
	if q.Action == "stop" {
		return apply()
	}
	local := appProof(q.App)
	return withAppDatabase(ctx, root, q.App, func() error {
		return haagentfs.WithApp(ctx, root, node, ws.ID, "check", q.App.ID, local[:], apply)
	})
}
