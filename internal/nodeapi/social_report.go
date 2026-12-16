package nodeapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
)

const HALoginPath = "/internal/v1/node/ha/login-report"

func HALoginReceipt(data []byte, challenge string, caps []string, body []byte) string {
	digest := sha256.Sum256(data)
	return receipt("login-report/"+hex.EncodeToString(digest[:]), challenge, caps, body)
}

func loginEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, caps []string) {
	var q contracts.HALoginQuery
	if json.Unmarshal(body, &q) != nil || !q.ValidAt(time.Now()) || q.DCS.Workspace.NodeID != id || q.DCS.Workspace.Generation != generation {
		w.WriteHeader(400)
		return
	}
	canonical, _ := json.Marshal(q)
	if !bytes.Equal(canonical, body) {
		w.WriteHeader(400)
		return
	}
	image := os.Getenv("NODE_HA_STANDBY_IMAGE")
	if !appsEnabled() || q.DCS.Workspace.Seat == "A" && image != os.Getenv("NODE_HA_PRIMARY_IMAGE") {
		w.WriteHeader(404)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var report contracts.LoginReport
	err := withAppDatabase(ctx, root, contracts.HAAppRequest{DCS: q.DCS, SeedID: q.SeedID, PrimaryID: q.PrimaryID, StandbyID: q.StandbyID, SystemID: q.SystemID}, func() error {
		var err error
		report, err = (hapgprimary.Runner{Root: root, Image: image}).LoginReport(ctx, q)
		return err
	})
	if err != nil || ctx.Err() != nil {
		w.WriteHeader(409)
		return
	}
	raw, _ := json.Marshal(report)
	w.Header().Set(HAReceiptHeader, HALoginReceipt(raw, challenge, caps, body))
	w.WriteHeader(200)
	w.Write(raw)
}
