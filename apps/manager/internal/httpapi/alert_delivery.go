package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
)

type deliveryStatus struct {
	Revision    int64 `json:"revision"`
	Configured  bool  `json:"configured"`
	Environment bool  `json:"environment"`
	Heartbeat   bool  `json:"heartbeat"`
}

func delivery(ctx context.Context, o RouterOptions) (deliveryStatus, secrets.Delivery, error) {
	var d secrets.Delivery
	id := o.Auth.k3sSocial["id"]
	if o.Projects.AuthAdmin != nil && !o.Projects.AuthAdmin.BoundProject(ctx, id) {
		return deliveryStatus{}, d, errSample
	}
	s := deliveryStatus{Environment: o.ClusterNotifications, Heartbeat: o.AlertHeartbeat}
	var enabled bool
	var env secrets.Envelope
	var version sql.NullInt64
	e := o.ClusterAudit.DB().QueryRowContext(ctx, "SELECT revision,enabled,envelope_version,nonce,ciphertext FROM cluster_alert_delivery WHERE project=?", id).Scan(&s.Revision, &enabled, &version, &env.Nonce, &env.Ciphertext)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return s, d, errSample
	}
	if enabled {
		if s.Environment || !version.Valid {
			return s, d, errPolicyChanged
		}
		env.Version = int(version.Int64)
		d, e = o.HACipher.OpenDelivery(id, s.Revision, env)
		if e != nil {
			return s, d, errSample
		}
		s.Heartbeat = d.Heartbeat
	}
	s.Configured = s.Environment || enabled
	return s, d, nil
}

func saveDelivery(ctx context.Context, o RouterOptions, actor, action string, revision int64, d secrets.Delivery) (string, error) {
	id := o.Auth.k3sSocial["id"]
	current, old, e := delivery(ctx, o)
	if e != nil {
		return "", e
	}
	if current.Environment || current.Revision != revision || revision < 0 || action == "disable" && !current.Configured {
		return "", errPolicyChanged
	}
	enabled := action == "configure"
	var v, nonce, data any
	if enabled {
		seal, err := o.HACipher.SealDelivery(id, revision+1, d)
		if err != nil {
			return "", err
		}
		v, nonce, data = seal.Version, seal.Nonce, seal.Ciphertext
	} else if action != "disable" || d != (secrets.Delivery{}) {
		return "", errSample
	}
	event := eventID()
	e = o.ClusterAudit.InTx(ctx, func(tx *sql.Tx) error {
		var rev int64
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT revision FROM cluster_alert_delivery WHERE project=?),0),
   EXISTS(SELECT 1 FROM alert_outbox q JOIN cluster_audit a ON q.event=a.id WHERE a.project=?)`, id, id).Scan(&rev, &pending); err != nil {
			return err
		}
		// A signing-key rotation can unblock retries. Never retarget queued events.
		if rev != revision || pending && (!enabled || !current.Configured || d.Endpoint != old.Endpoint) {
			return errPolicyChanged
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO cluster_alert_delivery(project,revision,enabled,envelope_version,nonce,ciphertext)
    VALUES(?,?,?,?,?,?) ON CONFLICT(project) DO UPDATE SET revision=excluded.revision,enabled=excluded.enabled,
    envelope_version=excluded.envelope_version,nonce=excluded.nonce,ciphertext=excluded.ciphertext WHERE cluster_alert_delivery.revision=?`, id, revision+1, enabled, v, nonce, data, revision)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errPolicyChanged
		}
		if !enabled || d.Endpoint != old.Endpoint {
			if _, err := tx.ExecContext(ctx, "UPDATE cluster_alert_state SET notified=0 WHERE project=?", id); err != nil {
				return err
			}
		}
		now := time.Now().Unix()
		_, err = tx.ExecContext(ctx, "INSERT INTO cluster_audit VALUES(?,?,?,?,?,?,?,?)", event, id, actor, "delivery."+action, now, now, "succeeded", fmt.Sprintf("revision %d → %d, heartbeat=%t", revision, revision+1, d.Heartbeat))
		return err
	})
	return event, e
}

func registerAlertDelivery(mux *http.ServeMux, o RouterOptions) {
	mux.Handle("POST /api/alert-delivery", ProtectAPI(o.Auth, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx := r.Context()
		u, ok := IdentityFromContext(ctx)
		deny := func() {
			writeError(w, 403, "ACCESS_DENIED", "An administrator and a fresh authenticator code are required.")
		}
		if !ok || u.Role != "admin" || !u.MFA || u.Recovery || u.MustChangePassword || o.ClusterReadOnly || o.ClusterNotifications || o.HACipher == nil {
			deny()
			return
		}
		var in struct {
			Action      string           `json:"action"`
			Revision    *int64           `json:"revision"`
			Destination secrets.Delivery `json:"destination"`
			Password    string           `json:"password"`
			Code        string           `json:"code"`
		}
		if decodeJSON(w, r, &in) != nil || in.Revision == nil || *in.Revision < 0 || !(in.Action == "configure" && in.Destination.Valid() || in.Action == "disable" && in.Destination == (secrets.Delivery{})) {
			writeError(w, 400, "INVALID_DELIVERY", "Use a public HTTPS URL on port 443 and a signing key of at least 32 characters.")
			return
		}
		if o.Auth.Service.VerifyAdminFactor(ctx, u, in.Password, in.Code) != nil {
			deny()
			return
		}
		event, e := saveDelivery(ctx, o, u.AdminID, in.Action, *in.Revision, in.Destination)
		if errors.Is(e, errPolicyChanged) {
			writeError(w, 409, "CONFLICT", "Reload current settings. Queued events must drain before switching or disabling the destination.")
			return
		}
		if e != nil {
			writeError(w, 503, "UNAVAILABLE", "Delivery settings unavailable.")
			return
		}
		w.Header().Set("X-Operation-ID", event)
		writeJSON(w, 200, map[string]string{"operation": event})
	})))
}

// The hostname stays in the HTTPS URL for certificate verification. Resolve
// afresh on each connection, validate the whole answer, then dial the checked
// address directly. Do not follow redirects or inherit a host proxy.
var reservedDestinations = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

func publicDestination(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, block := range reservedDestinations {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}
func deliveryDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, e := net.SplitHostPort(addr)
	if e != nil || port != "443" {
		return nil, errSample
	}
	ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host+".")
	if e != nil || len(ips) == 0 {
		return nil, errSample
	}
	for _, ip := range ips {
		if !publicDestination(ip) {
			return nil, errSample
		}
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	for _, ip := range ips {
		conn, e := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if e == nil {
			return conn, nil
		}
	}
	return nil, errSample
}
