package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
)

// The immutable seed supplies the system identifier, workspace and manifest.
// Only operation IDs and lifecycle state are saved for a Patroni run.
const primaryQuery = `SELECT r.id,r.server_id,r.seed_id,r.dcs_id,r.state,r.created_at_ns,r.updated_at_ns,
 p.system_id,p.workspace_id,p.manifest_sha256
 FROM ha_primaries r JOIN ha_seeds p ON r.seed_id=p.id AND r.server_id=p.server_id`

func scanHAPrimary(row interface{ Scan(...any) error }) (contracts.HAPrimary, error) {
	var p contracts.HAPrimary
	var created, updated int64
	err := row.Scan(&p.ID, &p.ServerID, &p.SeedID, &p.DCSID, &p.State, &created, &updated, &p.SystemID, &p.WorkspaceID, &p.ManifestSHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return contracts.HAPrimary{}, ErrNotFound
	}
	if err != nil {
		return contracts.HAPrimary{}, err
	}
	p.CreatedAt, p.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	if !contracts.ValidPGSystemID(p.SystemID) {
		return contracts.HAPrimary{}, ErrHAConflict
	}
	return p, nil
}

func (s *Store) HAPrimary(ctx context.Context, id string) (contracts.HAPrimary, error) {
	return scanHAPrimary(s.db.QueryRowContext(ctx, primaryQuery+" WHERE r.id=?", id))
}

func (s *Store) HAPrimaries(ctx context.Context) ([]contracts.HAPrimary, error) {
	rows, err := s.db.QueryContext(ctx, primaryQuery+" WHERE r.state<>'stopped' ORDER BY r.created_at_ns DESC,r.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAPrimary{}
	for rows.Next() {
		p, err := scanHAPrimary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func checkPrimaryInputs(ctx context.Context, tx *sql.Tx, p contracts.HAPrimary) error {
	seed, err := scanHASeed(tx.QueryRowContext(ctx, seedQuery+" WHERE p.id=?", p.SeedID))
	if errors.Is(err, ErrNotFound) {
		return ErrHAConflict
	}
	if err != nil {
		return err
	}
	if seed.State != "initialized" || seed.ServerID != p.ServerID || seed.WorkspaceID != p.WorkspaceID || seed.SystemID != p.SystemID || seed.ManifestSHA256 != p.ManifestSHA256 || p.CreatedAt.Before(seed.UpdatedAt) {
		return ErrHAConflict
	}
	d, err := scanHADCS(tx.QueryRowContext(ctx, dcsQuery+" WHERE d.id=?", p.DCSID))
	if errors.Is(err, ErrNotFound) {
		return ErrHAConflict
	}
	if err != nil {
		return err
	}
	if d.State != "running" || d.ServerID != p.ServerID || d.WorkspaceID != p.WorkspaceID || d.ManifestSHA256 != p.ManifestSHA256 || p.CreatedAt.Before(d.UpdatedAt) || p.ID == d.TrustID {
		return ErrHAConflict
	}
	return checkDCSInputs(ctx, tx, d)
}

func (s *Store) BeginHAPrimary(ctx context.Context, p contracts.HAPrimary) error {
	if !haID.MatchString(p.ID) || p.ID == p.ServerID || p.ID == p.SeedID || p.ID == p.DCSID || p.ID == p.WorkspaceID || p.State != "starting" || !validNodeTime(p.CreatedAt) || !p.CreatedAt.Equal(p.UpdatedAt) || p.CreatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, p.ServerID); err != nil {
			return err
		}
		if err := checkPrimaryInputs(ctx, tx, p); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_primaries(id,server_id,seed_id,dcs_id,state,created_at_ns,updated_at_ns)
 VALUES(?,?,?,?,'starting',?,?) ON CONFLICT DO NOTHING`, p.ID, p.ServerID, p.SeedID, p.DCSID, p.CreatedAt.UnixNano(), p.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}

func (s *Store) UpdateHAPrimary(ctx context.Context, before, after contracts.HAPrimary) error {
	if !validNodeTime(after.UpdatedAt) || after.UpdatedAt.Before(before.UpdatedAt) || after.UpdatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	switch {
	case before.State == "starting" && after.State == "running":
	case (before.State == "starting" || before.State == "running") && after.State == "stopping":
	case before.State == "stopping" && after.State == "stopped":
	default:
		return ErrHAConflict
	}
	expected := before
	expected.State, expected.UpdatedAt = after.State, after.UpdatedAt
	if expected != after {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		current, err := scanHAPrimary(tx.QueryRowContext(ctx, primaryQuery+" WHERE r.id=?", before.ID))
		if err != nil {
			return err
		}
		before.CreatedAt, before.UpdatedAt = before.CreatedAt.UTC(), before.UpdatedAt.UTC()
		if current != before {
			return ErrHAConflict
		}
		if after.State == "running" {
			if err := checkPrimaryInputs(ctx, tx, after); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_primaries SET state=?,updated_at_ns=? WHERE id=? AND state=? AND updated_at_ns=?`, after.State, after.UpdatedAt.UnixNano(), before.ID, before.State, before.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}
