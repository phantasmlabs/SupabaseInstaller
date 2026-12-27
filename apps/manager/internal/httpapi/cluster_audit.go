package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/store"
)

type eventKey struct{}
type auditEvent struct {
	ID       string `json:"id"`
	Actor    string `json:"actor"`
	Action   string `json:"action"`
	At       int64  `json:"at"`
	Finished int64  `json:"finished,omitempty"`
	Outcome  string `json:"outcome"`
	Details  string `json:"details,omitempty"`
}
type auditWriter struct {
	http.ResponseWriter
	status int
	code   string
}

func (w *auditWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func eventID() string { var id [16]byte; rand.Read(id[:]); return hex.EncodeToString(id[:]) }

func auditHistory(w http.ResponseWriter, r *http.Request, db *store.Store, id string) {
	rows, err := db.DB().QueryContext(r.Context(), `SELECT id,actor,action,started,coalesce(finished,0),outcome,details FROM cluster_audit WHERE project=? ORDER BY started DESC,rowid DESC LIMIT 500`, id)
	fail := func() { writeError(w, 503, "AUDIT_UNAVAILABLE", "Audit history unavailable.") }
	if err != nil {
		fail()
		return
	}
	defer rows.Close()
	events := []auditEvent{}
	for rows.Next() {
		var e auditEvent
		if rows.Scan(&e.ID, &e.Actor, &e.Action, &e.At, &e.Finished, &e.Outcome, &e.Details) != nil {
			fail()
			return
		}
		events = append(events, e)
	}
	if rows.Err() != nil {
		fail()
		return
	}
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="cluster-audit.json"`)
	}
	writeJSON(w, 200, events)
}

type observation struct {
	policy          *alertPolicy
	notify          bool
	managedDelivery bool
	readOnly        bool
	db              *store.Store
	project         string
	event           *auditEvent
}

func sampleLimits(ctx context.Context) (infrastructureLimits, error) {
	o, ok := ctx.Value(eventKey{}).(*observation)
	if !ok {
		return defaultLimits(), nil
	}
	if o.policy == nil {
		p, err := policy(ctx, o.db, o.project)
		if err != nil {
			return infrastructureLimits{}, err
		}
		o.policy = &p
	}
	return *o.policy.Limits, nil
}

// Store only changes to the fixed alarm codes. Never persist a worker reply.
func alarms(ctx context.Context, source string, at int64, codes []string) error {
	return recordAlarms(ctx, source, at, codes, 0, nil)
}

func recordHealth(ctx context.Context, h *clusterHealth) error {
	now := time.Now().Unix()
	if h.At < now-60 || h.At > now+5 {
		// The independent probe reports missing samples. A future timestamp
		// must not advance the high-water mark and suppress valid incidents.
		return nil
	}
	// Missing evidence is not a recovery. Keep earlier incidents until a
	// fresh sample of the corresponding subsystem actually clears them.
	var unknown []string
	if h.Blocked != "" || h.Quorum == "" || h.Quorum == "unknown" {
		unknown = append(unknown, "quorum")
	}
	if h.Blocked != "" || h.Controller == "" || h.Controller == "unknown" || (h.Controller == "recorded" && h.Heartbeat == 0) {
		unknown = append(unknown, "controller")
	}
	if h.Blocked != "" || h.Sync == nil || h.Expected == nil {
		unknown = append(unknown, "replication")
	}
	if h.Blocked != "" || h.Gateway == "" || h.External == "" || h.External == "unknown" {
		unknown = append(unknown, "gateway")
	}
	if h.ExternalCertificateDays == nil {
		unknown = append(unknown, "externalCertificate")
	}
	if h.Operations == nil || h.Operations.Realtime == nil {
		unknown = append(unknown, "realtimePeer", "peerCertificate", "realtimeWAL")
	} else if r := h.Operations.Realtime; r.Phase == "transition" || r.Phase == "unverified" {
		unknown = append(unknown, "peerCertificate", "realtimeWAL")
	}
	if h.Operations == nil || len(h.Operations.NodeDisks) == 0 {
		unknown = append(unknown, "nodeDisk", "diskSample")
	} else {
		for _, v := range h.Operations.NodeDisks {
			if v == nil {
				unknown = append(unknown, "nodeDisk")
				break
			}
		}
	}
	if h.Operations == nil || h.InventoryUnavailable || h.Blocked != "" {
		unknown = append(unknown, "inventory", "metrics", "connections", "wal", "disk", "certificate", "errors", "replicas")
	} else {
		if _, measured := h.Operations.Signals["gatewayErrors"]; !measured {
			unknown = append(unknown, "errors")
		}
		if h.Operations.CertificateDays == nil {
			unknown = append(unknown, "certificate")
		}
		if h.Operations.Lag == nil {
			unknown = append(unknown, "wal")
		}
	}
	return recordAlarms(ctx, "health", h.At, h.Alerts, 0, unknown)
}
func recordAlarms(ctx context.Context, source string, at int64, codes []string, revision int64, unknown []string) error {
	o, ok := ctx.Value(eventKey{}).(*observation)
	if !ok {
		return nil
	}
	codes = append([]string(nil), codes...)
	return o.db.InTx(ctx, func(tx *sql.Tx) error {
		notify := o.notify
		if o.managedDelivery {
			if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM cluster_alert_delivery WHERE project=? AND enabled=1)", o.project).Scan(&notify); e != nil {
				return e
			}
		}
		if revision > 0 || o.policy != nil {
			var current int64
			if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(revision),0) FROM cluster_alert_policy WHERE project=?", o.project).Scan(&current); err != nil {
				return err
			}
			if revision > 0 && revision != current || o.policy != nil && o.policy.Revision != current {
				return errPolicyChanged
			}
		}
		var previous string
		var sampled int64
		var notified bool
		err := tx.QueryRowContext(ctx, "SELECT sampled,alarms,notified FROM cluster_alert_state WHERE project=? AND source=?", o.project, source).Scan(&sampled, &previous, &notified)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if at < sampled {
			return nil
		}
		for _, code := range strings.Split(previous, ", ") {
			if slices.Contains(unknown, code) && !slices.Contains(codes, code) {
				codes = append(codes, code)
			}
		}
		sort.Strings(codes)
		state := strings.Join(codes, ", ")
		if _, err = tx.ExecContext(ctx, `INSERT INTO cluster_alert_state VALUES(?,?,?,?,?) ON CONFLICT(project,source) DO UPDATE SET sampled=excluded.sampled,alarms=excluded.alarms,notified=excluded.notified`, o.project, source, at, state, notify || previous == state && notified); err != nil {
			return err
		}
		if previous == state && (state == "" || !notify || notified) {
			return nil
		}
		outcome := "alert"
		if state == "" {
			outcome = "cleared"
			state = previous
		}
		id := eventID()
		_, err = tx.ExecContext(ctx, `INSERT INTO cluster_audit VALUES(?,?,?,?,?,?,?,?)`, id, o.project, "monitor", source, at, at, outcome, state)
		if err == nil && notify && (outcome == "alert" || notified) {
			_, err = tx.ExecContext(ctx, "INSERT INTO alert_outbox(event) VALUES(?)", id)
		}
		return err
	})
}

var imageTag = regexp.MustCompile(`^[a-zA-Z0-9._/-]+:[a-zA-Z0-9._-]+$`)

func versionEvidence(ctx context.Context, result *lifecycleResult) {
	o, ok := ctx.Value(eventKey{}).(*observation)
	if !ok || o.event == nil {
		return
	}
	var versions []string
	for role, to := range result.Updates {
		from := result.Previous[role]
		if aliyunDNSLabel.MatchString(role) && imageTag.MatchString(from) && imageTag.MatchString(to) && len(from)+len(to) < 300 {
			versions = append(versions, role+" "+from+" → "+to)
		}
	}
	sort.Strings(versions)
	o.event.Details = strings.Join(versions, ", ")
}

// Runs inside ProtectAPI. No raw URL, body, approval, credentials or error text is logged.
func clusterAudit(o RouterOptions, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/projects/"), "/")
		id := o.Auth.k3sSocial["id"]
		if !o.Auth.projectServers || id == "" || parts[0] != id {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		user, ok := IdentityFromContext(r.Context())
		if !ok || user.MustChangePassword || user.AdminID == "" {
			writeError(w, 403, "ACCESS_DENIED", "An active administrator session is required.")
			return
		}
		fail := func() {
			writeError(w, 503, "AUDIT_UNAVAILABLE", "Cluster audit unavailable. Check the Manager database.")
		}
		if o.ClusterAudit == nil {
			fail()
			return
		}
		obs := &observation{db: o.ClusterAudit, project: id, readOnly: o.ClusterReadOnly, notify: o.ClusterNotifications, managedDelivery: !o.ClusterNotifications}
		r = r.WithContext(context.WithValue(r.Context(), eventKey{}, obs))
		if len(parts) == 2 && parts[1] == "audit" && r.Method == "GET" {
			auditHistory(w, r, o.ClusterAudit, id)
			return
		}
		if r.Method == "GET" || r.Method == "HEAD" {
			next.ServeHTTP(w, r)
			return
		}
		action := "project.change"
		var req joinRequest
		revoke := len(parts) == 2 && parts[1] == "revoke-other-sessions" && r.Method == "POST"
		if revoke {
			action = "sessions.revokeOthers"
			var input struct {
				Password string `json:"password"`
			}
			if decodeJSON(w, r, &input) != nil {
				writeError(w, 400, "INVALID_CONFIRMATION", "Invalid confirmation.")
				return
			}
			req.AdminPassword = input.Password
		} else if len(parts) == 2 && parts[1] == "servers" && r.Method == "POST" {
			if !readJoinRequest(http.MaxBytesReader(w, r.Body, 96<<10), &req) {
				writeError(w, 400, "INVALID_JOIN", "Invalid cluster request.")
				return
			}
			data, _ := json.Marshal(req)
			r.Body = io.NopCloser(bytes.NewReader(data))
			action = req.Action
			if action == "essStatus" || action == "scalingStatus" {
				next.ServeHTTP(w, r)
				return
			}
			if req.Operation != "" {
				action += "." + req.Operation
			}
		} else if len(parts) > 1 {
			switch parts[1] {
			case "worker-changes":
				if len(parts) == 3 && (parts[2] == "plan" || parts[2] == "apply") {
					action = "worker." + parts[2]
				}
			case "backups", "functions", "auth", "secrets", "settings", "configuration", "auth-keys":
				action = parts[1] + ".change"
				if r.Method == "POST" || r.Method == "DELETE" || r.Method == "PATCH" || r.Method == "PUT" {
					action = parts[1] + "." + r.Method
				}
			}
		}
		e := auditEvent{ID: eventID(), Actor: user.AdminID, Action: action, At: time.Now().Unix(), Outcome: "unconfirmed"}
		if _, err := o.ClusterAudit.DB().ExecContext(r.Context(), `INSERT INTO cluster_audit(id,project,actor,action,started,outcome) VALUES(?,?,?,?,?,?)`, e.ID, id, e.Actor, action, e.At, e.Outcome); err != nil {
			fail()
			return
		}
		obs.event = &e
		w.Header().Set("X-Operation-ID", e.ID)
		out := &auditWriter{ResponseWriter: w}
		defer func() {
			switch {
			case out.status == 202 || e.Outcome == "accepted":
				e.Outcome = "accepted"
			case out.status >= 200 && out.status < 300 && e.Details != "Worker reported a failure":
				e.Outcome = "succeeded"
			case out.status == 409:
				e.Outcome = "blocked"
			case out.status == 401 || out.status == 403:
				e.Outcome = "denied"
			case out.status >= 400 && out.status < 500:
				e.Outcome = "invalid"
			}
			if out.code != "" {
				e.Details = strings.TrimSpace(out.code + " " + e.Details)
			}
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
			defer cancel()
			// An interrupted update leaves the original unconfirmed receipt intact.
			_, _ = o.ClusterAudit.DB().ExecContext(ctx, "UPDATE cluster_audit SET finished=?,outcome=?,details=? WHERE id=? AND project=?", time.Now().Unix(), e.Outcome, e.Details, e.ID, id)
		}()
		if o.ClusterReadOnly {
			writeError(out, 403, "READ_ONLY", "Cluster changes are disabled.")
			return
		}
		if revoke || req.Action == "lifecycleApply" && (req.Operation == "delete" || req.Operation == "services" || req.Operation == "rollback") {
			if req.AdminPassword == "" || o.Auth.Service.VerifyPassword(r.Context(), user, req.AdminPassword) != nil {
				writeError(out, 403, "RECENT_AUTH_REQUIRED", "Confirm the current administrator password.")
				return
			}
		}
		if revoke {
			token, valid := sessionToken(r)
			if !valid {
				writeError(out, 403, "ACCESS_DENIED", "Active administrator session required.")
				return
			}
			hash := sha256.Sum256([]byte(token))
			if _, err := o.ClusterAudit.DB().ExecContext(r.Context(), "DELETE FROM sessions WHERE admin_id=? AND id_hash<>?", user.AdminID, hash[:]); err != nil {
				writeError(out, 503, "REVOKE_FAILED", "Session revocation not confirmed.")
				return
			}
			out.WriteHeader(204)
			return
		}
		next.ServeHTTP(out, r)
	})
}
