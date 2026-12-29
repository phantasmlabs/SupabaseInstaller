package nodeapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/haapps"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
)

const HAAppLogPath = "/internal/v1/node/ha/apps/logs"
const HAAppEventsHeader = "X-HA-App-Events"
const HAAppLogHeader = "X-HA-App-Logs"

func HAAppLogReceipt(value, challenge string, caps []string, body []byte) string {
	return receipt("app-logs/"+value, challenge, caps, body)
}

const HAAppPath = "/internal/v1/node/ha/apps"

func HAAppReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("apps", challenge, capabilities, body)
}

func appBinding(q contracts.HAAppRequest) contracts.HAAppRequest {
	q.Password, q.JWTSecret, q.DCS.Action = "", "", "check"
	q.Releases = slices.Clone(q.Releases)
	for i := range q.Releases {
		q.Releases[i].Source = nil
	}
	return q
}

func appProof(q contracts.HAAppRequest) [32]byte {
	q = appBinding(q)
	q.Action = ""
	raw, _ := json.Marshal(q)
	return sha256.Sum256(raw)
}

// appRuntime operates only on requests bound to this agent's workspace.
// Authentication, database ownership, placement pins and receipts stay in nodeapi.
type appRuntime interface {
	Apply(context.Context, contracts.HAAppRequest) error
	Logs(context.Context, contracts.HAAppRequest) (contracts.HAAppLogs, error)
}

type checkedApps struct{ haapps.Runner }

func (a checkedApps) Apply(ctx context.Context, q contracts.HAAppRequest) error {
	if q.Action == "start" {
		image := os.Getenv("NODE_HA_STANDBY_IMAGE")
		if q.DCS.Workspace.Seat == "A" {
			image = os.Getenv("NODE_HA_PRIMARY_IMAGE")
		}
		if err := (hapgprimary.Runner{Root: a.Root, Image: image}).VerifySigningIdentity(ctx, q); err != nil {
			return err
		}
	}
	return a.Runner.Apply(ctx, q)
}

func dockerAppRuntime(root string) appRuntime {
	return checkedApps{haapps.Runner{Root: root, ReadReplicas: readReplicasEnabled(), LocalLogs: os.Getenv("NODE_HA_APP_LOGS") == "1"}}
}

func appEndpoint(ctx context.Context, w http.ResponseWriter, body []byte, root, id string, generation int64, challenge string, capabilities []string, logs, events bool, newRuntime func(string) appRuntime) {
	q, ok := contracts.DecodeHAAppRequest(body, time.Now())
	defer func() {
		for _, f := range q.Releases {
			clear(f.Source)
		}
	}()
	d := q.DCS
	ws := d.Workspace
	if !ok || logs && q.Action != "check" || ws.NodeID != id || ws.Generation != generation {
		w.WriteHeader(400)
		return
	}
	if q.Action != "stop" && !appsEnabled() {
		w.WriteHeader(404)
		return
	}
	node := ".ha-work-" + ws.NodeID
	proof := appProof(q)
	var summary contracts.HAAppLogs
	apply := func() error {
		return haagentfs.WithApp(ctx, root, node, ws.ID, q.Action, q.ID, proof[:], func() error {
			runner := newRuntime(root)
			if logs {
				var err error
				summary, err = runner.Logs(ctx, q)
				return err
			}
			return runner.Apply(ctx, q)
		})
	}
	var err error
	if q.Action == "stop" {
		err = apply()
	} else {
		err = withAppDatabase(ctx, root, q, apply)
	}
	if err != nil || ctx.Err() != nil {
		w.WriteHeader(409)
		return
	}
	if logs {
		if !events {
			summary.Events = nil
			summary.Truncated = false
		}
		raw, _ := json.Marshal(summary)
		w.Header().Set(HAAppLogHeader, string(raw))
		w.Header().Set(HAReceiptHeader, HAAppLogReceipt(string(raw), challenge, capabilities, body))
	} else {
		w.Header().Set(HAReceiptHeader, HAAppReceipt(challenge, capabilities, body))
	}
	w.WriteHeader(204)
}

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

func readReplicasEnabled() bool {
	return os.Getenv("NODE_HA_READ_REPLICAS") == "1"
}
