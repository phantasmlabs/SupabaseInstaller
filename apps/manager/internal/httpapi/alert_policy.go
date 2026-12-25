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
	Limits      *infrastructureLimits `json:"limits,omitempty"`
	Revision    int64                 `json:"revision"`
	Latency     int                   `json:"latencyMs"`
	Queue       int                   `json:"storageQueue"`
	Jobs        *int                  `json:"storageJobs,omitempty"`
	Connections int                   `json:"realtimeConnections"`
}

type infrastructureLimits struct {
	Connections int `json:"connectionsPct"`
	WAL         int `json:"lagMiB"`
	Disk        int `json:"diskPct"`
	Certificate int `json:"certificateDays"`
	Errors      int `json:"errorsPct"`
	Backup      int `json:"backupHours"`
}

func defaultLimits() infrastructureLimits { return infrastructureLimits{90, 64, 10, 14, 1, 24} }
func (l infrastructureLimits) valid() bool {
	return l.Connections > 0 && l.Connections <= 100 && l.WAL > 0 && l.WAL <= 1048576 && l.Disk > 0 && l.Disk <= 100 && l.Certificate > 0 && l.Certificate <= 365 && l.Errors > 0 && l.Errors <= 100 && l.Backup > 0 && l.Backup <= 8760
}

func policy(ctx context.Context, db *store.Store, id string) (alertPolicy, error) {
	l := defaultLimits()
	p := alertPolicy{Limits: &l, Jobs: new(int)}
	if db == nil {
		return p, nil
	}
	err := db.DB().QueryRowContext(ctx, "SELECT revision,latency_ms,storage_queue,realtime_connections,connections_pct,lag_mib,disk_pct,cert_days,error_pct,backup_hours,storage_jobs FROM cluster_alert_policy WHERE project=?", id).Scan(&p.Revision, &p.Latency, &p.Queue, &p.Connections, &l.Connections, &l.WAL, &l.Disk, &l.Certificate, &l.Errors, &l.Backup, p.Jobs)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if !l.valid() {
		return p, errPolicyChanged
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
	registerAlertDelivery(mux, o)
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
		status, _, e := delivery(ctx, o)
		if e != nil {
			fail()
			return
		}
		if r.Method == "GET" {
			p, e := policy(ctx, db, id)
			var pending, retries int
			if e != nil || db.DB().QueryRowContext(ctx, "SELECT count(*),coalesce(max(q.attempts),0) FROM alert_outbox q JOIN cluster_audit a ON a.id=q.event WHERE a.project=?", id).Scan(&pending, &retries) != nil {
				fail()
				return
			}
			writeJSON(w, 200, map[string]any{"policy": p, "delivery": status, "configured": status.Configured, "readOnly": o.ClusterReadOnly, "pending": pending, "attempts": retries})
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
		if p.Limits == nil || p.Jobs == nil {
			previous, e := policy(ctx, db, id)
			if e != nil {
				fail()
				return
			}
			if p.Limits == nil {
				p.Limits = previous.Limits
			}
			if p.Jobs == nil {
				p.Jobs = previous.Jobs
			}
		}
		if !p.Limits.valid() || *p.Jobs < 0 || *p.Jobs > 1000000 {
			writeError(w, 400, "INVALID_POLICY", "Check infrastructure limits.")
			return
		}
		if (in.Action != "save" && !(in.Action == "test" && status.Configured)) || p.Revision < 0 || p.Latency < 0 || p.Latency > 3600000 || p.Queue < 0 || p.Queue > 1000000 || p.Connections < 0 || p.Connections > 10000000 {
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
				l := p.Limits
				res, e := tx.ExecContext(ctx, `INSERT INTO cluster_alert_policy(project,revision,latency_ms,storage_queue,realtime_connections,connections_pct,lag_mib,disk_pct,cert_days,error_pct,backup_hours,storage_jobs)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(project) DO UPDATE SET revision=excluded.revision,latency_ms=excluded.latency_ms,storage_queue=excluded.storage_queue,realtime_connections=excluded.realtime_connections,
				connections_pct=excluded.connections_pct,lag_mib=excluded.lag_mib,disk_pct=excluded.disk_pct,cert_days=excluded.cert_days,error_pct=excluded.error_pct,backup_hours=excluded.backup_hours,storage_jobs=excluded.storage_jobs WHERE cluster_alert_policy.revision=?`, id, rev+1, p.Latency, p.Queue, p.Connections, l.Connections, l.WAL, l.Disk, l.Certificate, l.Errors, l.Backup, *p.Jobs, rev)
				if e != nil {
					return e
				}
				if n, e := res.RowsAffected(); e != nil || n != 1 {
					return errPolicyChanged
				}
				detail = fmt.Sprintf("revision %d → %d, latencyMs=%d storageQueue=%d storageJobs=%d realtimeConnections=%d", rev, rev+1, p.Latency, p.Queue, *p.Jobs, p.Connections)
				detail += fmt.Sprintf(" connectionsPct=%d lagMiB=%d diskPct=%d certificateDays=%d errorsPct=%d backupHours=%d", l.Connections, l.WAL, l.Disk, l.Certificate, l.Errors, l.Backup)
			} else {
				if !status.Environment {
					var current bool
					if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM cluster_alert_delivery WHERE project=? AND revision=? AND enabled=1)", id, status.Revision).Scan(&current); e != nil || !current {
						return errPolicyChanged
					}
				}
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

func (p alertPolicy) markMissing(h *clusterHealth) {
	if h == nil || h.Operations == nil {
		return
	}
	x := h.Operations
	// No request latency is expected while the gateway is idle.
	for key, required := range map[string]bool{
		"storageJobs": p.Jobs != nil && *p.Jobs > 0, "storageQueue": p.Queue > 0,
		"realtimeConnections": p.Connections > 0, "restLatencyMs": p.Latency > 0 && x.Signals["restRps"] > 0,
	} {
		if _, ok := x.Signals[key]; required && !ok {
			x.MetricsMissing = true
		}
	}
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
		{"storageJobs", "jobs", *p.Jobs},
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
		if e := recordAlarms(ctx, "business."+v.code, h.At, codes, p.Revision, nil); e != nil {
			return e
		}
	}
	return nil
}
