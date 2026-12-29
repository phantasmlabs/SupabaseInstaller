package store

import (
	"context"
	"database/sql"
	"time"

	"supabase-manager/internal/contracts"
)

// Resolve the original node from the immutable manifest, never from a request.
const writerQuery = "SELECT " + serverColumns + `,b.id,b.primary_id,b.seat,b.state,b.created_at_ns,b.updated_at_ns,r.seed_id,r.dcs_id,p.system_id,p.workspace_id,p.manifest_sha256` + serverFrom + `
 JOIN ha_primaries r ON r.server_id=s.id
 JOIN ha_seeds p ON p.id=r.seed_id AND p.server_id=s.id
 JOIN ha_writers b ON b.primary_id=r.id`

func scanHAWriter(row interface{ Scan(...any) error }) (contracts.HAWriter, error) {
	var b contracts.HAWriter
	var created, updated int64
	server, _, err := scanHAServer(row, &b.ID, &b.PrimaryID, &b.Seat, &b.State, &created, &updated, &b.SeedID, &b.DCSID, &b.SystemID, &b.WorkspaceID, &b.ManifestSHA256)
	if err != nil {
		return contracts.HAWriter{}, err
	}
	if (b.Seat != "A" && b.Seat != "B" && b.Seat != "C") || !contracts.ValidPGSystemID(b.SystemID) || server.ManifestSHA256 != b.ManifestSHA256 {
		return contracts.HAWriter{}, ErrHAConflict
	}
	if server.Members[b.Seat[0]-'A'].Ports["writer"] <= 0 {
		return contracts.HAWriter{}, ErrHAConflict
	}
	b.Port = 5432
	b.ServerID, b.NodeID = server.ID, server.Members[b.Seat[0]-'A'].NodeID
	b.CreatedAt, b.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	return b, nil
}

func (s *Store) HAWriter(ctx context.Context, id string) (contracts.HAWriter, error) {
	return scanHAWriter(s.db.QueryRowContext(ctx, writerQuery+" WHERE b.id=?", id))
}

func (s *Store) HAWriters(ctx context.Context) ([]contracts.HAWriter, error) {
	rows, err := s.db.QueryContext(ctx, writerQuery+" WHERE b.state<>'stopped' ORDER BY b.created_at_ns DESC,b.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAWriter{}
	for rows.Next() {
		b, err := scanHAWriter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func checkWriterInputs(ctx context.Context, tx *sql.Tx, b contracts.HAWriter) error {
	if b.Port != 5432 {
		return ErrHAConflict
	}
	server, _, err := readHAServer(ctx, tx, b.ServerID)
	if err != nil {
		return err
	}
	if server.State != "prepared" || server.Members[b.Seat[0]-'A'].Ports["writer"] <= 0 {
		return ErrHAConflict
	}
	// Use exactly the same allocation, trust and DCS freshness checks that
	// guard a new replica. A proxy never receives replication credentials.
	return checkStandbyInputs(ctx, tx, contracts.HAStandby{ID: b.ID, ServerID: b.ServerID, PrimaryID: b.PrimaryID,
		DCSID: b.DCSID, SeedID: b.SeedID, WorkspaceID: b.WorkspaceID, SystemID: b.SystemID,
		ManifestSHA256: b.ManifestSHA256, CreatedAt: b.CreatedAt, Seat: b.Seat, NodeID: b.NodeID})
}

func (s *Store) BeginHAWriter(ctx context.Context, b contracts.HAWriter, replicas [2]string) error {
	if !haID.MatchString(b.ID) || b.ID == b.PrimaryID || b.ID == b.ServerID || b.ID == b.SeedID ||
		b.ID == b.DCSID || b.ID == b.WorkspaceID || (b.Seat != "A" && b.Seat != "B" && b.Seat != "C") || b.State != "starting" ||
		!validNodeTime(b.CreatedAt) || !b.CreatedAt.Equal(b.UpdatedAt) || b.CreatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, b.ServerID); err != nil {
			return err
		}
		if err := checkWriterInputs(ctx, tx, b); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM ha_standbys WHERE primary_id=? AND state='running'
 AND ((seat='B' AND id=?) OR (seat='C' AND id=?))`, b.PrimaryID, replicas[0], replicas[1]).Scan(&count); err != nil {
			return err
		}
		if count != 2 || b.ID == replicas[0] || b.ID == replicas[1] {
			return ErrHAConflict
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_writers(id,primary_id,seat,state,created_at_ns,updated_at_ns)
 VALUES(?,?,?,'starting',?,?) ON CONFLICT DO NOTHING`,
			b.ID, b.PrimaryID, b.Seat, b.CreatedAt.UnixNano(), b.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}

func (s *Store) UpdateHAWriter(ctx context.Context, before, after contracts.HAWriter) error {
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
		current, err := scanHAWriter(tx.QueryRowContext(ctx, writerQuery+" WHERE b.id=?", before.ID))
		if err != nil {
			return err
		}
		before.CreatedAt, before.UpdatedAt = before.CreatedAt.UTC(), before.UpdatedAt.UTC()
		if current != before {
			return ErrHAConflict
		}
		if after.State == "running" {
			// A handoff can start while the last proxy health check is in flight.
			var switching bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ha_switches WHERE primary_id=? AND state='switching')`, after.PrimaryID).Scan(&switching); err != nil {
				return err
			}
			if switching {
				return ErrHAConflict
			}

			if err := checkWriterInputs(ctx, tx, after); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_writers SET state=?,updated_at_ns=? WHERE id=? AND state=? AND updated_at_ns=?`, after.State, after.UpdatedAt.UnixNano(), before.ID, before.State, before.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}
