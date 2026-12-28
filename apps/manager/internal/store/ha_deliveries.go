package store

import (
	"context"
	"database/sql"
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
