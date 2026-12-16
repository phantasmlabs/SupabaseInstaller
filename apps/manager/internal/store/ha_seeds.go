package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
)

const seedQuery = "SELECT " + serverColumns + `,p.id,p.server_id,p.dcs_id,p.workspace_id,p.manifest_sha256,p.state,p.system_id,
 p.created_at_ns,p.updated_at_ns` + serverFrom + " JOIN ha_seeds p ON p.server_id=s.id AND NOT EXISTS(SELECT 1 FROM ha_data_purges x WHERE x.seed_id=p.id)"

func scanHASeed(row interface{ Scan(...any) error }) (contracts.HASeed, error) {
	var p contracts.HASeed
	var created, updated int64
	server, _, err := scanHAServer(row, &p.ID, &p.ServerID, &p.DCSID, &p.WorkspaceID, &p.ManifestSHA256, &p.State, &p.SystemID, &created, &updated)
	if err != nil {
		return contracts.HASeed{}, err
	}
	p.CreatedAt, p.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	if server.State != "prepared" || server.ManifestSHA256 != p.ManifestSHA256 || p.CreatedAt.Before(server.CreatedAt) ||
		(p.State == "initialized" && !contracts.ValidPGSystemID(p.SystemID)) {
		return contracts.HASeed{}, ErrHAConflict
	}
	return p, nil
}

// HASeed looks up the only allowed initialization by server, including a
// pending operation whose first Agent response may have been lost.
func (s *Store) HASeed(ctx context.Context, serverID string) (contracts.HASeed, error) {
	return scanHASeed(s.db.QueryRowContext(ctx, seedQuery+" WHERE p.server_id=?", serverID))
}

func (s *Store) HASeeds(ctx context.Context) ([]contracts.HASeed, error) {
	rows, err := s.db.QueryContext(ctx, seedQuery+" ORDER BY p.created_at_ns DESC,p.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HASeed{}
	for rows.Next() {
		p, err := scanHASeed(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) BeginHASeed(ctx context.Context, p contracts.HASeed) error {
	if !haID.MatchString(p.ID) || p.ID == p.ServerID || p.ID == p.WorkspaceID || p.ID == p.DCSID ||
		p.State != "initializing" || p.SystemID != "" || !validNodeTime(p.CreatedAt) || !validNodeTime(p.UpdatedAt) || p.UpdatedAt.Before(p.CreatedAt) || p.UpdatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, p.ServerID); err != nil {
			return err
		}
		d, err := scanHADCS(tx.QueryRowContext(ctx, dcsQuery+" WHERE d.id=?", p.DCSID))
		if errors.Is(err, ErrNotFound) {
			return ErrHAConflict
		}
		if err != nil {
			return err
		}
		if d.State != "running" || p.ServerID != d.ServerID || p.WorkspaceID != d.WorkspaceID || p.ManifestSHA256 != d.ManifestSHA256 || p.CreatedAt.Before(d.UpdatedAt) || p.ID == d.TrustID {
			return ErrHAConflict
		}
		if err := checkDCSInputs(ctx, tx, d); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_seeds(id,server_id,dcs_id,workspace_id,manifest_sha256,state,system_id,created_at_ns,updated_at_ns)
 VALUES(?,?,?,?,?,'initializing','',?,?) ON CONFLICT DO NOTHING`, p.ID, p.ServerID, p.DCSID, p.WorkspaceID, p.ManifestSHA256, p.CreatedAt.UnixNano(), p.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}

// The receipt describes an offline database, not a running leader. A stop or
// restart of the original quorum cannot invalidate an acknowledged disk write.
func (s *Store) CompleteHASeed(ctx context.Context, before, after contracts.HASeed) error {
	if before.State != "initializing" || before.SystemID != "" || after.State != "initialized" || !contracts.ValidPGSystemID(after.SystemID) ||
		!validNodeTime(before.CreatedAt) || !validNodeTime(before.UpdatedAt) || !validNodeTime(after.UpdatedAt) || after.UpdatedAt.Before(before.UpdatedAt) || after.UpdatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	expected := before
	expected.State, expected.SystemID, expected.UpdatedAt = after.State, after.SystemID, after.UpdatedAt
	expected.CreatedAt, after.CreatedAt = expected.CreatedAt.UTC(), after.CreatedAt.UTC()
	if expected != after {
		return ErrHAConflict
	}
	result, err := s.db.ExecContext(ctx, `UPDATE ha_seeds SET state='initialized',system_id=?,updated_at_ns=?
 WHERE id=? AND server_id=? AND dcs_id=? AND workspace_id=? AND manifest_sha256=? AND state='initializing' AND system_id=''
 AND created_at_ns=? AND updated_at_ns=?`, after.SystemID, after.UpdatedAt.UnixNano(), before.ID, before.ServerID, before.DCSID, before.WorkspaceID, before.ManifestSHA256, before.CreatedAt.UnixNano(), before.UpdatedAt.UnixNano())
	return haChanged(result, err)
}
