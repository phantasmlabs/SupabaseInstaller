package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"time"
)

var errSample = errors.New("cluster sample unavailable")

// Read only the same fixed status command used by the project console.
// Never synthesize a Manager login, reuse an administrator cookie or run a plan.
func sampleHealth(ctx context.Context, o RouterOptions) (*clusterHealth, error) {
	b := o.Auth.k3sSocial
	if !filepath.IsAbs(o.ProjectServersSocket) || !clusterID.MatchString(b["id"]) || b["cluster"] == "" {
		return nil, errSample
	}
	dial := net.Dialer{Timeout: 2 * time.Second}
	conn, e := dial.DialContext(ctx, "unix", o.ProjectServersSocket)
	if e != nil {
		return nil, errSample
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	msg := map[string]any{"cluster": b["cluster"], "namespace": b["namespace"], "project": b["name"], "id": b["id"], "request": joinRequest{Action: "status"}}
	var s joinState
	if conn.SetDeadline(time.Now().Add(45*time.Second)) != nil || json.NewEncoder(conn).Encode(msg) != nil ||
		json.NewDecoder(io.LimitReader(conn, 256<<10)).Decode(&s) != nil || s.Cluster != b["cluster"] || s.Nodes == nil || s.Busy || s.Error != "" || s.Health == nil || !s.validHealth() {
		return nil, errSample
	}
	s.Health.Alerts = s.Health.alarms(time.Now().Unix())
	if _, monitoring := ctx.Value(eventKey{}).(*observation); !monitoring && businessAlerts(ctx, o.ClusterAudit, b["id"], s.Health) != nil {
		return nil, errSample
	}
	return s.Health, nil
}

type monitor struct {
	opts     RouterOptions
	endpoint string
	key      []byte
	client   *http.Client
}

func NewMonitor(o RouterOptions, endpoint, key string) (func(context.Context), error) {
	u, e := url.Parse(endpoint)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(key) < 32 || o.Projects.AuthAdmin == nil || o.ClusterAudit == nil || (o.ClusterSocketDir != "" && !filepath.IsAbs(o.ClusterSocketDir)) || !filepath.IsAbs(o.ProjectServersSocket) {
		return nil, errSample
	}
	b := o.Projects.AuthAdmin.K3sProject()
	if !clusterID.MatchString(b["id"]) || b["cluster"] == "" || b["namespace"] == "docker" || b["name"] == "" || o.Projects.AuthAdmin.K3sID() != b["id"] {
		return nil, errSample
	}
	o.Auth.k3sSocial = b
	m := monitor{o, endpoint, []byte(key), &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	return m.run, nil
}
func (m monitor) poll(ctx context.Context) {
	o := m.opts
	b := o.Auth.k3sSocial
	ctx = context.WithValue(ctx, eventKey{}, &observation{notify: true, db: o.ClusterAudit, project: b["id"]})
	record := func(source string, codes []string) {
		if alarms(ctx, source, time.Now().Unix(), codes) != nil {
			slog.Error("cluster alert persistence failed", "source", source)
		}
	}
	h, e := sampleHealth(ctx, o)
	if e != nil || h.At < time.Now().Unix()-60 || h.At > time.Now().Unix()+5 {
		record("health.probe", []string{"sample"})
	} else {
		record("health.probe", nil)
		if recordHealth(ctx, h) != nil || businessAlerts(ctx, o.ClusterAudit, b["id"], h) != nil {
			slog.Error("health alert persistence failed")
		}
	}
	result, e := runClusterCommand(ctx, o.ClusterSocketDir, clusterCommand{Project: b["id"], Namespace: b["namespace"], Cluster: b["cluster"], Application: b["name"], Action: "history"})
	if e != nil || result.BackupDisabled {
		record("recovery.probe", []string{"backup"})
		return
	}
	record("recovery.probe", nil)
	record("recovery", backupAlerts(result.Jobs, result.Drill, time.Now()))
}
func (m monitor) deliver(ctx context.Context) error {
	db := m.opts.ClusterAudit.DB()
	id := m.opts.Auth.k3sSocial["id"]
	for range 12 {
		var event auditEvent
		var attempts int
		var due int64
		err := db.QueryRowContext(ctx, `SELECT a.id,a.action,a.started,a.outcome,a.details,q.attempts,q.due FROM alert_outbox q JOIN cluster_audit a ON a.id=q.event WHERE a.project=? AND a.actor='monitor' ORDER BY q.seq LIMIT 1`, id).Scan(&event.ID, &event.Action, &event.At, &event.Outcome, &event.Details, &attempts, &due)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if due > time.Now().Unix() {
			return nil
		}

		data, _ := json.Marshal(struct {
			Project string     `json:"project"`
			Event   auditEvent `json:"event"`
		}{id, event})
		req, err := http.NewRequestWithContext(ctx, "POST", m.endpoint, bytes.NewReader(data))
		if err != nil {
			return errSample
		}
		mac := hmac.New(sha256.New, m.key)
		mac.Write(data)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-SBI-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("Idempotency-Key", event.ID)
		res, e := m.client.Do(req)
		if res != nil {
			res.Body.Close()
		}
		if e != nil || res.StatusCode < 200 || res.StatusCode >= 300 {
			_, err = db.ExecContext(ctx, "UPDATE alert_outbox SET attempts=attempts+1,due=? WHERE event=?", time.Now().Unix()+int64(min(900, 30<<min(attempts, 5))), event.ID)
			if err != nil {
				return err
			}
			return errSample
		}
		if _, err = db.ExecContext(ctx, "DELETE FROM alert_outbox WHERE event=?", event.ID); err != nil {
			return err
		}
	}
	return nil
}
func (m monitor) run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		m.poll(ctx)
		if m.deliver(ctx) != nil {
			slog.Warn("cluster webhook pending retry")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
