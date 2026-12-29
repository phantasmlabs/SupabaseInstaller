package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

// Both kinds of Server delivery own three immutable digests and track the
// same per-seat progress. Only certificate deliveries have a deadline.
// All SQL identifiers come from these two internal specifications.
type haDeliveryKind struct {
	table, initial, complete string
	expiring                 bool
}

var (
	trustKind     = haDeliveryKind{table: "ha_trusts", initial: "installing", complete: "installed", expiring: true}
	workspaceKind = haDeliveryKind{table: "ha_workspaces", initial: "preparing", complete: "ready"}
)

type haDeliveryMember struct{ Seat, NodeID, State, SHA256 string }

type haDelivery struct {
	ID, ServerID, ManifestSHA256, State string
	CreatedAt, UpdatedAt, ExpiresAt     time.Time
	Members                             [3]haDeliveryMember
}

func (k haDeliveryKind) valid(t haDelivery, server contracts.HAServer) bool {
	if !haID.MatchString(t.ID) || t.ID == t.ServerID || t.ServerID != server.ID ||
		!nodeidentity.ValidFingerprint(t.ManifestSHA256) || t.ManifestSHA256 != server.ManifestSHA256 ||
		!validNodeTime(t.CreatedAt) || !validNodeTime(t.UpdatedAt) ||
		t.CreatedAt.Before(server.CreatedAt) || t.UpdatedAt.Before(t.CreatedAt) {
		return false
	}
	if k.expiring {
		if !validNodeTime(t.ExpiresAt) || !t.ExpiresAt.After(t.CreatedAt) || t.ExpiresAt.Nanosecond() != 0 ||
			t.ExpiresAt.After(t.CreatedAt.Add(24*time.Hour)) ||
			((t.State == k.initial || t.State == k.complete) && !t.UpdatedAt.Before(t.ExpiresAt)) {
			return false
		}
	} else if !t.ExpiresAt.IsZero() {
		return false
	}
	for i, m := range t.Members {
		if m.Seat != string(rune('A'+i)) || m.Seat != server.Members[i].Seat || m.NodeID != server.Members[i].NodeID ||
			!validNodeID(m.NodeID) || !nodeidentity.ValidFingerprint(m.SHA256) {
			return false
		}
		switch t.State {
		case k.initial, "removing":
			if m.State != "pending" && m.State != "verified" && !(t.State == "removing" && m.State == "removed") {
				return false
			}
		case k.complete:
			if m.State != "verified" {
				return false
			}
		case "removed":
			if m.State != "removed" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Reserve the recipients and persist only public evidence, not the files.
func (s *Store) beginHADelivery(ctx context.Context, k haDeliveryKind, server contracts.HAServer, report contracts.HAPreflightReport, t haDelivery) error {
	if t.State != k.initial || !k.valid(t, server) {
		return ErrHAConflict
	}
	for _, m := range t.Members {
		if m.State != "pending" {
			return ErrHAConflict
		}
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAEnrollment(ctx, tx, server.ID); err != nil {
			return err
		}
		a, err := matchPreparedServer(ctx, tx, server)
		if err != nil {
			return err
		}
		if err = checkHAServerTx(ctx, tx, a, server.Slug, report); err != nil {
			return err
		}
		raw, err := json.Marshal(report)
		if err != nil {
			return ErrHAConflict
		}
		now := time.Now()
		if t.UpdatedAt.After(now) || (k.expiring && !now.Before(t.ExpiresAt)) {
			return ErrHAConflict
		}
		columns := "id,server_id,manifest_sha256,state,created_at_ns,updated_at_ns,a_sha256,b_sha256,c_sha256,fresh_report_json"
		values := "?,?,?,?,?,?,?,?,?,?"
		args := []any{t.ID, t.ServerID, t.ManifestSHA256, t.State, t.CreatedAt.UnixNano(), t.UpdatedAt.UnixNano(),
			t.Members[0].SHA256, t.Members[1].SHA256, t.Members[2].SHA256, string(raw)}
		if k.expiring {
			columns += ",expires_at_ns"
			values += ",?"
			args = append(args, t.ExpiresAt.UnixNano())
		}
		result, err := tx.ExecContext(ctx, "INSERT INTO "+k.table+"("+columns+`,a_state,b_state,c_state)
 VALUES(`+values+`,'pending','pending','pending') ON CONFLICT DO NOTHING`, args...)
		return haChanged(result, err)
	})
}

// Seat names and node IDs come from the same immutable Server manifest even
// after retirement and allocation release. Do not project the Server envelope.
func (k haDeliveryKind) query() string { return k.queryExtra("") }

func (k haDeliveryKind) queryExtra(extra string) string {
	expires := "NULL"
	if k.expiring {
		expires = "t.expires_at_ns"
	}
	return "SELECT " + serverColumns + `,t.id,t.server_id,t.manifest_sha256,t.state,t.created_at_ns,t.updated_at_ns,` + expires +
		`,t.a_sha256,t.b_sha256,t.c_sha256,t.a_state,t.b_state,t.c_state` + extra + serverFrom + " JOIN " + k.table + " t ON t.server_id=s.id"
}

type haDeliveryRecord struct {
	receipt    haDelivery
	server     contracts.HAServer
	allocation contracts.HAAllocation
}

func (k haDeliveryKind) scan(row interface{ Scan(...any) error }, extra ...any) (haDeliveryRecord, error) {
	var t haDelivery
	var created, updated int64
	var expires sql.NullInt64
	cols := []any{&t.ID, &t.ServerID, &t.ManifestSHA256, &t.State, &created, &updated, &expires,
		&t.Members[0].SHA256, &t.Members[1].SHA256, &t.Members[2].SHA256,
		&t.Members[0].State, &t.Members[1].State, &t.Members[2].State}
	server, a, err := scanHAServer(row, append(cols, extra...)...)
	if err != nil {
		return haDeliveryRecord{}, err
	}
	t.CreatedAt, t.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	if expires.Valid {
		t.ExpiresAt = time.Unix(0, expires.Int64).UTC()
	}
	for i, m := range server.Members {
		t.Members[i].Seat, t.Members[i].NodeID = m.Seat, m.NodeID
	}
	if !k.valid(t, server) || (server.State != "prepared" && t.State != "removed") {
		return haDeliveryRecord{}, ErrHAConflict
	}
	return haDeliveryRecord{t, server, a}, nil
}

func (s *Store) haDelivery(ctx context.Context, k haDeliveryKind, id string) (haDelivery, error) {
	record, err := k.scan(s.db.QueryRowContext(ctx, k.query()+` WHERE t.id=?`, id))
	return record.receipt, err
}

func listHADeliveries[T any](ctx context.Context, db *sql.DB, k haDeliveryKind, project func(haDelivery) T) ([]T, error) {
	rows, err := db.QueryContext(ctx, k.query()+` WHERE t.state<>'removed' ORDER BY t.created_at_ns DESC,t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		record, err := k.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, project(record.receipt))
	}
	return out, rows.Err()
}

func sameDelivery(a, b haDelivery) bool {
	return a.ID == b.ID && a.ServerID == b.ServerID && a.ManifestSHA256 == b.ManifestSHA256 && a.State == b.State &&
		a.Members == b.Members && a.CreatedAt.Equal(b.CreatedAt) && a.UpdatedAt.Equal(b.UpdatedAt) && a.ExpiresAt.Equal(b.ExpiresAt)
}

func (k haDeliveryKind) validUpdate(from, to haDelivery) bool {
	if to.UpdatedAt.Before(from.UpdatedAt) {
		return false
	}
	switch from.State {
	case k.initial:
		if to.State != k.initial && to.State != k.complete && to.State != "removing" {
			return false
		}
	case k.complete:
		if to.State != "removing" {
			return false
		}
	case "removing":
		if to.State != "removing" && to.State != "removed" {
			return false
		}
	default:
		return false
	}
	// Only the aggregate state, member states and update time may advance.
	from.State, from.UpdatedAt = to.State, to.UpdatedAt
	for i, m := range from.Members {
		next := to.Members[i].State
		if m.State == next {
			continue
		}
		if to.State == "removing" || to.State == "removed" {
			if next != "removed" {
				return false
			}
		} else if m.State != "pending" || next != "verified" {
			return false
		}
		from.Members[i].State = next
	}
	return sameDelivery(from, to)
}

// updateHADelivery compares the entire previous receipt in a BEGIN IMMEDIATE
// transaction. Timestamp ties cannot erase an Agent's recorded progress.
func (s *Store) updateHADelivery(ctx context.Context, k haDeliveryKind, before, after haDelivery) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		record, err := k.scan(tx.QueryRowContext(ctx, k.query()+` WHERE t.id=?`, before.ID))
		if err != nil {
			return err
		}
		saved := record.receipt
		if !sameDelivery(saved, before) || !k.validUpdate(saved, after) || !k.valid(after, record.server) {
			return ErrHAConflict
		}
		if after.State == k.complete {
			// An Agent may have been revoked while delivery was in flight.
			// Cleanup must not depend on node health or a fresh report.
			var raw string
			if err = tx.QueryRowContext(ctx, "SELECT fresh_report_json FROM "+k.table+" WHERE id=?", saved.ID).Scan(&raw); err != nil {
				return err
			}
			var report contracts.HAPreflightReport
			if json.Unmarshal([]byte(raw), &report) != nil {
				return ErrHAConflict
			}
			if err = checkHAServerTx(ctx, tx, record.allocation, record.server.Slug, report); err != nil {
				return err
			}
		}
		now := time.Now()
		if after.UpdatedAt.After(now) || (k.expiring && (after.State == k.initial || after.State == k.complete) && !now.Before(after.ExpiresAt)) {
			return ErrHAConflict
		}
		res, err := tx.ExecContext(ctx, "UPDATE "+k.table+` SET state=?,updated_at_ns=?,a_state=?,b_state=?,c_state=?
 WHERE id=? AND state=? AND updated_at_ns=?`, after.State, after.UpdatedAt.UnixNano(),
			after.Members[0].State, after.Members[1].State, after.Members[2].State, saved.ID, saved.State, saved.UpdatedAt.UnixNano())
		return haChanged(res, err)
	})
}
