package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
)

// Resolve the original node from the immutable manifest, never from a request.
const standbyQuery = "SELECT " + serverColumns + `,b.id,b.primary_id,b.seat,b.state,b.created_at_ns,b.updated_at_ns,r.seed_id,r.dcs_id,p.system_id,p.workspace_id,p.manifest_sha256` + serverFrom + `
 JOIN ha_primaries r ON r.server_id=s.id
 JOIN ha_seeds p ON p.id=r.seed_id AND p.server_id=s.id
 JOIN ha_standbys b ON b.primary_id=r.id`

func scanHAStandby(row interface{ Scan(...any) error }) (contracts.HAStandby, error) {
	var b contracts.HAStandby
	var created, updated int64
	server, _, err := scanHAServer(row, &b.ID, &b.PrimaryID, &b.Seat, &b.State, &created, &updated, &b.SeedID, &b.DCSID, &b.SystemID, &b.WorkspaceID, &b.ManifestSHA256)
	if err != nil {
		return contracts.HAStandby{}, err
	}
	if (b.Seat != "B" && b.Seat != "C") || !contracts.ValidPGSystemID(b.SystemID) || server.ManifestSHA256 != b.ManifestSHA256 {
		return contracts.HAStandby{}, ErrHAConflict
	}
	b.ServerID, b.NodeID = server.ID, server.Members[b.Seat[0]-'A'].NodeID
	b.CreatedAt, b.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	return b, nil
}

func (s *Store) HAStandby(ctx context.Context, id string) (contracts.HAStandby, error) {
	return scanHAStandby(s.db.QueryRowContext(ctx, standbyQuery+" WHERE b.id=?", id))
}
func (s *Store) HAStandbys(ctx context.Context) ([]contracts.HAStandby, error) {
	rows, err := s.db.QueryContext(ctx, standbyQuery+" WHERE b.state<>'stopped' ORDER BY b.created_at_ns DESC,b.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAStandby{}
	for rows.Next() {
		b, err := scanHAStandby(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func checkStandbyInputs(ctx context.Context, tx *sql.Tx, b contracts.HAStandby) error {
	p, err := scanHAPrimary(tx.QueryRowContext(ctx, primaryQuery+" WHERE r.id=?", b.PrimaryID))
	if errors.Is(err, ErrNotFound) {
		return ErrHAConflict
	}
	if err != nil {
		return err
	}
	if p.State != "running" || b.ServerID != p.ServerID || b.DCSID != p.DCSID || b.SeedID != p.SeedID || b.WorkspaceID != p.WorkspaceID || b.SystemID != p.SystemID || b.ManifestSHA256 != p.ManifestSHA256 || b.CreatedAt.Before(p.UpdatedAt) {
		return ErrHAConflict
	}
	d, err := scanHADCS(tx.QueryRowContext(ctx, dcsQuery+" WHERE d.id=?", b.DCSID))
	if err != nil {
		return err
	}
	if d.State != "running" || d.ServerID != b.ServerID || b.ID == d.TrustID || d.Members[b.Seat[0]-'A'].NodeID != b.NodeID {
		return ErrHAConflict
	}
	return checkDCSInputs(ctx, tx, d)
}

func (s *Store) BeginHAStandby(ctx context.Context, b contracts.HAStandby) error {
	if !haID.MatchString(b.ID) || b.ID == b.PrimaryID || b.ID == b.ServerID || b.ID == b.SeedID || b.ID == b.DCSID || b.ID == b.WorkspaceID || (b.Seat != "B" && b.Seat != "C") || b.State != "starting" || !validNodeTime(b.CreatedAt) || !b.CreatedAt.Equal(b.UpdatedAt) || b.CreatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, b.ServerID); err != nil {
			return err
		}
		if err := checkStandbyInputs(ctx, tx, b); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_standbys(id,primary_id,seat,state,created_at_ns,updated_at_ns) VALUES(?,?,?,'starting',?,?) ON CONFLICT DO NOTHING`, b.ID, b.PrimaryID, b.Seat, b.CreatedAt.UnixNano(), b.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}
func (s *Store) UpdateHAStandby(ctx context.Context, before, after contracts.HAStandby) error {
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
		current, err := scanHAStandby(tx.QueryRowContext(ctx, standbyQuery+" WHERE b.id=?", before.ID))
		if err != nil {
			return err
		}
		before.CreatedAt, before.UpdatedAt = before.CreatedAt.UTC(), before.UpdatedAt.UTC()
		if current != before {
			return ErrHAConflict
		}
		if after.State == "running" {
			if err := checkStandbyInputs(ctx, tx, after); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_standbys SET state=?,updated_at_ns=? WHERE id=? AND state=? AND updated_at_ns=?`, after.State, after.UpdatedAt.UnixNano(), before.ID, before.State, before.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}
