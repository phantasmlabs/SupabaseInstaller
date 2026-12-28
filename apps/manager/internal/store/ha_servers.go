package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

// DNS names are ASCII in both project and HA ingress contracts. Normalize
// case and a trailing root dot on either side of the shared name check.
func haDomainKey(value string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(value)), ".")
}

func validServerEnvelope(e secrets.Envelope) bool {
	return e.Version == 1 && len(e.Nonce) == 12 && !bytes.Equal(e.Nonce, make([]byte, 12)) && len(e.Ciphertext) > 16
}

// Read both immutable records in one SQLite snapshot. A retired identity can
// still have an allocated parent while it awaits explicit resource release.
const serverColumns = `s.id,s.active_id,s.slug,s.http_host,s.state,s.created_at_ns,s.manifest_json,
 a.stage_id,a.state,a.created_at_ns,a.snapshot_json`
const serverFrom = ` FROM ha_servers s JOIN ha_allocations a ON a.id=s.id`
const serverQuery = "SELECT " + serverColumns + serverFrom

func scanHAServer(row interface{ Scan(...any) error }, extra ...any) (contracts.HAServer, contracts.HAAllocation, error) {
	var server contracts.HAServer
	var a contracts.HAAllocation
	var active sql.NullString
	var id, slug, host, state, raw, stage, allocationState, snapshot string
	var created, allocated int64
	cols := []any{&id, &active, &slug, &host, &state, &created, &raw, &stage, &allocationState, &allocated, &snapshot}
	err := row.Scan(append(cols, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return server, a, ErrNotFound
	}
	if err != nil {
		return server, a, err
	}
	a, err = decodeHAAllocation(id, stage, allocationState, allocated, snapshot)
	if err != nil {
		return server, a, err
	}
	if active.Valid != (a.State == "allocated") || (active.Valid && active.String != id) ||
		json.Unmarshal([]byte(raw), &server) != nil || server.State != "prepared" || server.Slug != slug ||
		server.CreatedAt.UnixNano() != created || host != haDomainKey(a.Plan.Ingress.HTTPHost) {
		return contracts.HAServer{}, contracts.HAAllocation{}, ErrHAConflict
	}
	server.State = state
	if habootstrap.ValidateServer(server, a) != nil {
		return contracts.HAServer{}, contracts.HAAllocation{}, ErrHAConflict
	}
	return server, a, nil
}

func readHAServer(ctx context.Context, db rowQuerier, id string) (contracts.HAServer, contracts.HAAllocation, error) {
	return scanHAServer(db.QueryRowContext(ctx, serverQuery+` WHERE s.id=?`, id))
}

// HAServer includes retired tombstones, even after the allocation is released.
func (s *Store) HAServer(ctx context.Context, id string) (contracts.HAServer, error) {
	server, _, err := readHAServer(ctx, s.db, id)
	return server, err
}

func matchPreparedServer(ctx context.Context, tx *sql.Tx, server contracts.HAServer) (contracts.HAAllocation, error) {
	saved, a, err := readHAServer(ctx, tx, server.ID)
	if err != nil {
		return contracts.HAAllocation{}, err
	}
	if saved.State != "prepared" {
		return contracts.HAAllocation{}, ErrNotFound
	}
	server.CreatedAt = server.CreatedAt.UTC()
	if !reflect.DeepEqual(server, saved) {
		return contracts.HAAllocation{}, ErrHAConflict
	}
	return a, nil
}

// HAServerEnvelope is separate from list and manifest queries. Bind secret
// access to the full stored identity and never return partial credentials.
func (s *Store) HAServerEnvelope(ctx context.Context, server contracts.HAServer) (secrets.Envelope, error) {
	var envelope secrets.Envelope
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := matchPreparedServer(ctx, tx, server); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(envelope_version,0),nonce,ciphertext FROM ha_servers
 WHERE id=? AND state='prepared' AND NOT EXISTS(SELECT 1 FROM ha_password_rotations r WHERE r.server_id=ha_servers.id AND r.phase IN ('applying','rolling_back'))`, server.ID).Scan(&envelope.Version, &envelope.Nonce, &envelope.Ciphertext)
		if err != nil {
			return err
		}
		if !validServerEnvelope(envelope) {
			return ErrHAConflict
		}
		return nil
	})
	if err != nil {
		return secrets.Envelope{}, err
	}
	return envelope, nil
}
