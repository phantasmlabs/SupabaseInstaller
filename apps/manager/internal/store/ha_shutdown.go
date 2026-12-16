package store

import (
	"context"
	"database/sql"
	"errors"
)

// HAShutdown authorizes stops only for descendants of the named DCS run.
// Component journals remain the sole record of remote acknowledgements.
type HAShutdown struct{ Server, Hold, Run string }

func (s *Store) RequestHAShutdown(ctx context.Context, j HAShutdown) error {
	return haChanged(s.db.ExecContext(ctx, `UPDATE ha_maintenance SET shutdown=1
 WHERE server_id=? AND id=? AND run_id=?
 AND EXISTS (SELECT 1 FROM ha_dcs d JOIN ha_servers s ON d.server_id=s.id
 WHERE d.id=ha_maintenance.run_id AND d.server_id=ha_maintenance.server_id AND s.state='prepared'
 AND (d.state IN ('running','stopping') OR (d.state='stopped' AND ha_maintenance.shutdown=1)))
 AND NOT EXISTS (SELECT 1 FROM ha_trust_rotations t JOIN ha_postgres_rotations r ON r.next_id=t.id
 WHERE t.server_id=ha_maintenance.server_id AND (r.pending<>0 OR (r.verified<>0 AND NOT (r.verified=9 AND r.joint=1))))`, j.Server, j.Hold, j.Run))
}

// Only the trust ID pinned by this exact run is eligible. Reject replacement
// deployments or active overlap before stopping anything.
func (s *Store) RequestHARuntimeCleanup(ctx context.Context, j HAShutdown) error {
	return haChanged(s.db.ExecContext(ctx, `UPDATE ha_maintenance SET shutdown=1,cleanup=1
 WHERE server_id=? AND id=? AND run_id=?
 AND EXISTS (SELECT 1 FROM ha_dcs d JOIN ha_servers s ON d.server_id=s.id
 JOIN ha_trusts t ON t.id=d.trust_id AND t.server_id=d.server_id
 WHERE d.id=ha_maintenance.run_id AND d.server_id=ha_maintenance.server_id
 AND s.state='prepared' AND d.state IN ('running','stopping','stopped')
 AND NOT EXISTS(SELECT 1 FROM ha_trusts WHERE server_id=s.id AND id<>d.trust_id AND state<>'removed')
 AND NOT EXISTS(SELECT 1 FROM ha_trust_rotations WHERE server_id=s.id AND state<>'removed'))`, j.Server, j.Hold, j.Run))
}

const cleanupPending = `h.cleanup=1 AND NOT EXISTS(SELECT 1 FROM ha_dcs d
 JOIN ha_trusts t ON t.id=d.trust_id AND t.server_id=d.server_id
 WHERE d.id=h.run_id AND d.server_id=h.server_id AND d.state='stopped' AND t.state='removed')`

const shutdownPending = `h.shutdown=1 AND NOT EXISTS (SELECT 1 FROM ha_dcs d WHERE d.id=h.run_id AND d.server_id=h.server_id AND d.state='stopped')`

func (s *Store) PendingHAShutdowns(ctx context.Context) ([]HAShutdown, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.server_id,h.id,h.run_id FROM ha_maintenance h
 WHERE (`+shutdownPending+`) OR (`+cleanupPending+`)
 ORDER BY h.created_at_ns,h.server_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []HAShutdown
	for rows.Next() {
		var j HAShutdown
		if err := rows.Scan(&j.Server, &j.Hold, &j.Run); err != nil {
			return nil, err
		}
		pending = append(pending, j)
	}
	return pending, rows.Err()
}

// Re-read the authorization and all pending dependencies in a single snapshot.
// The optional trust cleanup follows the DCS stop. Stale workers can never
// walk a replacement cluster even if it uses the same Server identity.
func (s *Store) NextHAShutdown(ctx context.Context, j HAShutdown) (string, string, error) {
	var kind, id string
	err := s.db.QueryRowContext(ctx, `WITH authorized AS (
 SELECT d.id,d.state,d.trust_id,d.server_id,h.cleanup FROM ha_maintenance h JOIN ha_dcs d ON h.server_id=d.server_id AND h.run_id=d.id
 WHERE h.server_id=? AND h.id=? AND h.run_id=? AND h.shutdown=1
 ), p AS (SELECT r.id FROM ha_primaries r JOIN authorized a ON r.dcs_id=a.id WHERE r.state<>'stopped'),
 steps(priority,kind,id) AS (
 SELECT 0,'gateway',g.id FROM ha_gateways g JOIN p ON g.primary_id=p.id WHERE g.state<>'stopped'
 UNION ALL SELECT 1,'app',a.id FROM ha_apps a JOIN p ON a.primary_id=p.id WHERE a.state<>'stopped'
 UNION ALL SELECT 2,'writer',w.id FROM ha_writers w JOIN p ON w.primary_id=p.id WHERE w.state<>'stopped'
 UNION ALL SELECT 3,'standby',b.id FROM ha_standbys b JOIN p ON b.primary_id=p.id WHERE b.state<>'stopped'
 UNION ALL SELECT 4,'primary',id FROM p
 UNION ALL SELECT 5,'dcs',id FROM authorized WHERE state<>'stopped'
 UNION ALL SELECT 6,'candidate',r.id FROM authorized a JOIN ha_trust_rotations r ON r.current_id=a.trust_id AND r.server_id=a.server_id
 WHERE a.state='stopped' AND a.cleanup=1 AND r.state<>'removed' AND NOT EXISTS(SELECT 1 FROM ha_trust_handoffs h WHERE h.next_id=r.id)
 UNION ALL SELECT 7,'trust',a.trust_id FROM authorized a JOIN ha_trusts t ON t.id=a.trust_id AND t.server_id=a.server_id
 WHERE a.state='stopped' AND a.cleanup=1 AND t.state<>'removed'
 UNION ALL SELECT 8,'done',a.id FROM authorized a WHERE a.state='stopped' AND (a.cleanup=0 OR
 EXISTS(SELECT 1 FROM ha_trusts t WHERE t.id=a.trust_id AND t.server_id=a.server_id AND t.state='removed'))
 ) SELECT kind,id FROM steps ORDER BY priority,id LIMIT 1`, j.Server, j.Hold, j.Run).Scan(&kind, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrHAConflict
	}
	return kind, id, err
}
