package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"time"
)

// Call inside the same transaction that reserves the operation, never on
// verification or cleanup. A concurrent maintenance request must see either
// the pending operation or a committed reservation blocking the start.
func allowHAStart(ctx context.Context, tx *sql.Tx, server string) error {
	var held bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ha_maintenance WHERE server_id=?)", server).Scan(&held); err != nil {
		return err
	}
	if held {
		return ErrHAConflict
	}
	return nil
}

func (s *Store) HAMaintenance(ctx context.Context) (map[string]string, error) {
	holds, _, err := s.HAMaintenanceInventory(ctx)
	return holds, err
}

type HAMaintenanceStatus struct {
	Holds, Runs, Shutdowns, RuntimeCleanups, DataPurges map[string]string
}

func (s *Store) HAMaintenanceInventory(ctx context.Context) (map[string]string, map[string]string, error) {
	status, e := s.HAMaintenanceStatus(ctx)
	return status.Holds, status.Shutdowns, e
}

// A single snapshot prevents pairing an old cleanup request with a newer hold.
func (s *Store) HAMaintenanceStatus(ctx context.Context) (HAMaintenanceStatus, error) {
	var status HAMaintenanceStatus
	rows, err := s.db.QueryContext(ctx, `SELECT h.server_id,h.id,h.run_id,`+shutdownPending+`,`+cleanupPending+`,`+purgePending+` FROM ha_maintenance h`)
	if err != nil {
		return status, err
	}
	defer rows.Close()
	status = HAMaintenanceStatus{Holds: map[string]string{}, Runs: map[string]string{}, Shutdowns: map[string]string{}, RuntimeCleanups: map[string]string{}, DataPurges: map[string]string{}}
	for rows.Next() {
		var server, hold, run string
		var stopping, cleaning, purging bool
		if err := rows.Scan(&server, &hold, &run, &stopping, &cleaning, &purging); err != nil {
			return HAMaintenanceStatus{}, err
		}
		status.Holds[server], status.Runs[server] = hold, run
		if stopping {
			status.Shutdowns[server] = run
		}
		if purging {
			status.DataPurges[server] = run
		}
		if cleaning {
			status.RuntimeCleanups[server] = run
		}
	}
	return status, rows.Err()
}

func allowHAEnrollment(ctx context.Context, tx *sql.Tx, server string) error {
	var cleaning bool
	if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ha_maintenance WHERE server_id=?1 AND cleanup=1 UNION ALL SELECT 1 FROM ha_data_purges WHERE server_id=?1)", server).Scan(&cleaning); e != nil {
		return e
	}
	if cleaning {
		return ErrHAConflict
	}
	return nil
}

func (s *Store) HoldHA(ctx context.Context, server, run string) error {
	var nonce [16]byte
	rand.Read(nonce[:])
	return haChanged(s.db.ExecContext(ctx, `INSERT INTO ha_maintenance(server_id,id,run_id,created_at_ns)
 SELECT d.server_id,?,d.id,? FROM ha_dcs d JOIN ha_servers s ON s.id=d.server_id
 WHERE d.server_id=? AND d.id=? AND d.state='running' AND s.state='prepared'
 AND NOT EXISTS(SELECT 1 FROM ha_seeds WHERE server_id=d.server_id AND state='initializing')
 AND NOT EXISTS(SELECT 1 FROM ha_primaries p WHERE p.server_id=d.server_id AND (
   p.state='starting'
   OR EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=p.id AND state<>'closed')
   OR EXISTS(SELECT 1 FROM ha_standbys WHERE primary_id=p.id AND state='starting')
   OR EXISTS(SELECT 1 FROM ha_writers WHERE primary_id=p.id AND state='starting')
   OR EXISTS(SELECT 1 FROM ha_apps WHERE primary_id=p.id AND state='starting')
   OR EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=p.id AND state='starting')))
 ON CONFLICT DO NOTHING`, hex.EncodeToString(nonce[:]), time.Now().UnixNano(), server, run))
}

func (s *Store) ReleaseHAHold(ctx context.Context, server, hold string) error {
	return haChanged(s.db.ExecContext(ctx, `DELETE FROM ha_maintenance AS h WHERE server_id=? AND id=? AND NOT (`+shutdownPending+`) AND NOT (`+cleanupPending+`) AND NOT (`+purgePending+`)`, server, hold))
}
