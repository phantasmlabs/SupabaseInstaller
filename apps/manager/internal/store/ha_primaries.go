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
