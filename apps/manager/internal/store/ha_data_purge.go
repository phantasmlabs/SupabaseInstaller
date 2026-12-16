package store

import (
	"context"
	"database/sql"
	"errors"
)

type HAPurge struct {
	HAShutdown
	Workspace, Seed, System string
	Receipts                int
}

// This query is used before probing and again by the INSERT. Never persist a
// destructive authorization on failed probes or an expired maintenance hold.
const eligiblePurge = ` FROM ha_maintenance h JOIN ha_dcs d ON d.id=h.run_id AND d.server_id=h.server_id
 JOIN ha_trusts t ON t.id=d.trust_id AND t.server_id=d.server_id
 JOIN ha_servers s ON s.id=d.server_id
 JOIN ha_workspaces w ON w.id=d.workspace_id AND w.server_id=s.id AND w.manifest_sha256=d.manifest_sha256
 JOIN ha_seeds z ON z.server_id=s.id AND z.workspace_id=w.id AND z.manifest_sha256=d.manifest_sha256
 LEFT JOIN ha_data_purges p ON p.server_id=s.id AND p.workspace_id=w.id AND p.hold_id=h.id AND p.run_id=d.id AND p.seed_id=z.id
 WHERE h.server_id=? AND h.id=? AND h.run_id=? AND h.cleanup=1
 AND s.state='prepared' AND d.state='stopped' AND t.state='removed' AND z.state='initialized'
 AND (w.state='ready' OR p.receipts=7)
 AND NOT EXISTS(SELECT 1 FROM ha_dcs WHERE server_id=s.id AND state<>'stopped')
 AND NOT EXISTS(SELECT 1 FROM ha_trusts WHERE server_id=s.id AND state<>'removed')`

func (s *Store) HAPurgePlan(ctx context.Context, j HAShutdown) (HAPurge, error) {
	p := HAPurge{HAShutdown: j}
	err := s.db.QueryRowContext(ctx, `SELECT w.id,z.id,z.system_id,coalesce(p.receipts,-1)`+eligiblePurge, j.Server, j.Hold, j.Run).Scan(&p.Workspace, &p.Seed, &p.System, &p.Receipts)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrHAConflict
	}
	return p, err
}
func (s *Store) BeginHAPurge(ctx context.Context, p HAPurge) error {
	return haChanged(s.db.ExecContext(ctx, `INSERT INTO ha_data_purges(server_id,hold_id,run_id,workspace_id,seed_id)
 SELECT h.server_id,h.id,h.run_id,w.id,z.id`+eligiblePurge+` AND w.id=? AND z.id=? AND z.system_id=? ON CONFLICT DO NOTHING`, p.Server, p.Hold, p.Run, p.Workspace, p.Seed, p.System))
}
func (s *Store) AckHAPurge(ctx context.Context, p HAPurge, seat int) error {
	if seat < 0 || seat > 2 {
		return ErrHAConflict
	}
	return haChanged(s.db.ExecContext(ctx, `UPDATE ha_data_purges SET receipts=receipts|? WHERE server_id=? AND hold_id=? AND run_id=? AND workspace_id=? AND seed_id=?`, 1<<seat, p.Server, p.Hold, p.Run, p.Workspace, p.Seed))
}

const purgePending = `EXISTS(SELECT 1 FROM ha_data_purges p JOIN ha_workspaces w ON w.id=p.workspace_id WHERE p.server_id=h.server_id AND p.hold_id=h.id AND p.run_id=h.run_id AND (p.receipts<>7 OR w.state<>'removed'))`

func (s *Store) PendingHAPurges(ctx context.Context) ([]HAShutdown, error) {
	rows, e := s.db.QueryContext(ctx, `SELECT h.server_id,h.id,h.run_id FROM ha_maintenance h WHERE `+purgePending+` ORDER BY h.created_at_ns`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var jobs []HAShutdown
	for rows.Next() {
		var j HAShutdown
		if e := rows.Scan(&j.Server, &j.Hold, &j.Run); e != nil {
			return nil, e
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}
