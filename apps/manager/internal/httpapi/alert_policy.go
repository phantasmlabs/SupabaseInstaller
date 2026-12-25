package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"supabase-manager/apps/manager/internal/store"
)

type alertPolicy struct {
	Revision    int64 `json:"revision"`
	Latency     int   `json:"latencyMs"`
	Queue       int   `json:"storageQueue"`
	Connections int   `json:"realtimeConnections"`
}

func policy(ctx context.Context, db *store.Store, id string) (alertPolicy, error) {
	var p alertPolicy
	err := db.DB().QueryRowContext(ctx, "SELECT revision,latency_ms,storage_queue,realtime_connections FROM cluster_alert_policy WHERE project=?", id).Scan(&p.Revision, &p.Latency, &p.Queue, &p.Connections)
	if errors.Is(err, sql.ErrNoRows) {
		return alertPolicy{}, nil
	}
	return p, err
}

var errPolicyChanged = errors.New("alert settings changed")

func registerAlerts(mux *http.ServeMux, o RouterOptions) {
	if !o.Auth.projectServers || o.ClusterAudit == nil {
		return
	}
	id := o.Auth.k3sSocial["id"]
	db := o.ClusterAudit
	mux.Handle("/api/alert-settings", ProtectAPI(o.Auth, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx := r.Context()
		u, ok := IdentityFromContext(ctx)
		deny := func() {
			writeError(w, 403, "ACCESS_DENIED", "Administrator access and a fresh authenticator code required.")
		}
		fail := func() { writeError(w, 503, "UNAVAILABLE", "Alert settings unavailable.") }
		if !ok || u.Role != "admin" || !u.MFA || u.MustChangePassword || u.Recovery {
			deny()
			return
		}
		if r.Method == "GET" {
			p, e := policy(ctx, db, id)
			var pending, retries int
			if e != nil || db.DB().QueryRowContext(ctx, "SELECT count(*),coalesce(max(q.attempts),0) FROM alert_outbox q JOIN cluster_audit a ON a.id=q.event WHERE a.project=?", id).Scan(&pending, &retries) != nil {
				fail()
				return
			}
			writeJSON(w, 200, map[string]any{"policy": p, "configured": o.ClusterNotifications, "readOnly": o.ClusterReadOnly, "pending": pending, "attempts": retries})
			return
		}
		if r.Method != "POST" || o.ClusterReadOnly {
			deny()
			return
		}
		var in struct {
			Action   string       `json:"action"`
			Policy   *alertPolicy `json:"policy"`
			Password string       `json:"password"`
			Code     string       `json:"code"`
		}
		if decodeJSON(w, r, &in) != nil || in.Policy == nil {
			writeError(w, 400, "INVALID_POLICY", "Missing alert policy.")
			return
		}
		p := *in.Policy
		if (in.Action != "save" && !(in.Action == "test" && o.ClusterNotifications)) || p.Revision < 0 || p.Latency < 0 || p.Latency > 3600000 || p.Queue < 0 || p.Queue > 1000000 || p.Connections < 0 || p.Connections > 10000000 {
			writeError(w, 400, "INVALID_POLICY", "Check the action and alert limits.")
			return
		}
		if o.Auth.Service.VerifyAdminFactor(ctx, u, in.Password, in.Code) != nil {
			deny()
			return
		}
		op := eventID()
		err := db.InTx(ctx, func(tx *sql.Tx) error {
			now := time.Now().Unix()
			var rev int64
			if e := tx.QueryRowContext(ctx, "SELECT coalesce(max(revision),0) FROM cluster_alert_policy WHERE project=?", id).Scan(&rev); e != nil {
				return e
			}
			if rev != p.Revision {
				return errPolicyChanged
			}
			detail := ""
			if in.Action == "save" {
				res, e := tx.ExecContext(ctx, `INSERT INTO cluster_alert_policy VALUES(?,?,?,?,?) ON CONFLICT(project) DO UPDATE SET revision=excluded.revision,latency_ms=excluded.latency_ms,storage_queue=excluded.storage_queue,realtime_connections=excluded.realtime_connections WHERE cluster_alert_policy.revision=?`, id, rev+1, p.Latency, p.Queue, p.Connections, rev)
				if e != nil {
					return e
				}
				if n, e := res.RowsAffected(); e != nil || n != 1 {
					return errPolicyChanged
				}
				detail = fmt.Sprintf("revision %d → %d, latencyMs=%d storageQueue=%d realtimeConnections=%d", rev, rev+1, p.Latency, p.Queue, p.Connections)
			} else {
				detail = eventID()
				if _, e := tx.ExecContext(ctx, "INSERT INTO cluster_audit VALUES(?,?,?,?,?,?,?,?)", detail, id, "monitor", "notification.test", now, now, "test", ""); e != nil {
					return e
				}
				if _, e := tx.ExecContext(ctx, "INSERT INTO alert_outbox(event) VALUES(?)", detail); e != nil {
					return e
				}
			}
			_, e := tx.ExecContext(ctx, "INSERT INTO cluster_audit VALUES(?,?,?,?,?,?,?,?)", op, id, u.AdminID, "alerts."+in.Action, now, now, "succeeded", detail)
			return e
		})
		if errors.Is(err, errPolicyChanged) {
			writeError(w, 409, "CONFLICT", "Alert settings changed. Reload before continuing.")
			return
		}
		if err != nil {
			fail()
			return
		}
		w.Header().Set("X-Operation-ID", op)
		writeJSON(w, 200, map[string]string{"operation": op})
	})))
}

// Each optional signal has independent history. No reading is not a recovery.
func businessAlerts(ctx context.Context, db *store.Store, id string, h *clusterHealth) error {
	if db == nil || h.Operations == nil || h.Blocked != "" || h.At < time.Now().Unix()-60 || h.At > time.Now().Unix()+5 {
		return nil
	}
	p, e := policy(ctx, db, id)
	if e != nil || p.Revision == 0 {
		return e
	}
	for _, v := range []struct {
		key, code string
		limit     int
	}{
		{"restLatencyMs", "latency", p.Latency}, {"storageQueue", "queue", p.Queue}, {"realtimeConnections", "realtime", p.Connections},
	} {
		value, ok := h.Operations.Signals[v.key]
		if !ok && v.limit != 0 {
			continue
		}
		var codes []string
		if v.limit > 0 && value >= float64(v.limit) {
			codes = []string{v.code}
			h.Alerts = append(h.Alerts, v.code)
		}
		if e := recordAlarms(ctx, "business."+v.code, h.At, codes, p.Revision, false); e != nil {
			return e
		}
	}
	return nil
}
