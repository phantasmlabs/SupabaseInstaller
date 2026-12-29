package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

// DNS names are ASCII in both project and HA ingress contracts. Normalize
// case and a trailing root dot on either side of the shared name check.
func haDomainKey(value string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(value)), ".")
}

// Called under BEGIN IMMEDIATE both for preparation and for live verification.
// Another server cannot claim a name via a pending edit between these reads.
func checkHAServerTx(ctx context.Context, tx *sql.Tx, a contracts.HAAllocation, slug string, report contracts.HAPreflightReport) error {
	stage, _, err := readHAStage(ctx, tx, a.StageID)
	if err != nil {
		return err
	}
	if stage.State != "discarded" || stage.ReservationID != a.ID {
		return ErrHAConflict
	}
	host := haDomainKey(a.Plan.Ingress.HTTPHost)
	var conflict bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM projects WHERE lower(slug)=?1 OR (?2<>'' AND lower(rtrim(trim(domain),'.'))=?2)
 UNION ALL SELECT 1 FROM configuration_reservations
 WHERE resource_kind='domain' AND ?2<>'' AND lower(rtrim(trim(resource_key),'.'))=?2
 )`, slug, host).Scan(&conflict)
	if err != nil {
		return err
	}
	if conflict {
		return ErrHAConflict
	}
	return checkHAAllocationTx(ctx, tx, a, report)
}

func validServerEnvelope(e secrets.Envelope) bool {
	return e.Version == 1 && len(e.Nonce) == 12 && !bytes.Equal(e.Nonce, make([]byte, 12)) && len(e.Ciphertext) > 16
}

// PrepareHAServer binds a new identity to an allocation exactly once. No
// project, operation or runtime is created as part of this transaction.
func (s *Store) PrepareHAServer(ctx context.Context, server contracts.HAServer, report contracts.HAPreflightReport, envelope secrets.Envelope) error {
	if server.State != "prepared" || server.ID != server.AllocationID || !validServerEnvelope(envelope) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		a, err := readHAAllocation(ctx, tx, server.AllocationID)
		if err != nil {
			return err
		}
		server.CreatedAt = server.CreatedAt.UTC()
		if server.CreatedAt.After(time.Now()) || habootstrap.ValidateServer(server, a) != nil {
			return ErrHAConflict
		}
		if err := checkHAServerTx(ctx, tx, a, server.Slug, report); err != nil {
			return err
		}
		raw, err := json.Marshal(server)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_servers(id,active_id,slug,http_host,state,created_at_ns,manifest_json,envelope_version,nonce,ciphertext)
 VALUES(?,?,?,?,'prepared',?,?,?,?,?) ON CONFLICT DO NOTHING`, server.ID, a.ID, server.Slug, haDomainKey(a.Plan.Ingress.HTTPHost),
			server.CreatedAt.UnixNano(), string(raw), envelope.Version, envelope.Nonce, envelope.Ciphertext)
		return haChanged(result, err)
	})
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

func (s *Store) HAServers(ctx context.Context) ([]contracts.HAServer, error) {
	rows, err := s.db.QueryContext(ctx, serverQuery+` WHERE s.state='prepared' OR a.state='allocated' ORDER BY s.created_at_ns DESC,s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAServer{}
	for rows.Next() {
		server, _, err := scanHAServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, server)
	}
	return out, rows.Err()
}

func (s *Store) CheckHAServer(ctx context.Context, server contracts.HAServer, report contracts.HAPreflightReport) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		a, err := matchPreparedServer(ctx, tx, server)
		if err != nil {
			return err
		}
		return checkHAServerTx(ctx, tx, a, server.Slug, report)
	})
}

// Retirement must still work during a node outage. The allocation and name
// claims remain held until the administrator separately releases them.
func (s *Store) RetireHAServer(ctx context.Context, id string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		server, _, err := readHAServer(ctx, tx, id)
		if err != nil || server.State == "retired" {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_servers SET state='retired',envelope_version=NULL,nonce=NULL,ciphertext=NULL
 WHERE id=?1 AND state='prepared' AND NOT EXISTS(SELECT 1 FROM ha_maintenance WHERE server_id=?1) AND NOT EXISTS(
 SELECT 1 FROM ha_trusts WHERE server_id=?1 AND state<>'removed'
 UNION ALL SELECT 1 FROM ha_workspaces WHERE server_id=?1 AND state<>'removed')`, id)
		return haChanged(result, err)
	})
}
