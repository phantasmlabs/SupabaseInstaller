package store

import (
	"context"
	"database/sql"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

func (s *Store) HAAppReleases(ctx context.Context, id string) ([]contracts.HAFunctionRelease, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT name,sha256 FROM ha_app_releases WHERE app_id=? ORDER BY name", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.HAFunctionRelease
	for rows.Next() {
		var r contracts.HAFunctionRelease
		if err := rows.Scan(&r.Name, &r.SHA256); err != nil {
			return nil, err
		}
		if !contracts.ValidHAFunctionName(r.Name) || !nodeidentity.ValidFingerprint(r.SHA256) || len(out) >= contracts.MaxHAFunctionReleases {
			return nil, ErrHAConflict
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RollHAFunction changes only the desired version. Each app keeps the exact
// set captured by its start transaction, including during shutdown retries.
func (s *Store) RollHAFunction(ctx context.Context, id, name, target, previous string) error {
	return s.targetRelease(ctx, id, name, target, previous, nil)
}

// RollbackHAFunction changes intent only if every reviewed gateway, including
// the one currently drained, still owns its original rollout checkpoint.
func (s *Store) RollbackHAFunction(ctx context.Context, id, name, target, previous string, pins map[string]string) error {
	if len(pins) < 2 || len(pins) > 3 {
		return ErrHAConflict
	}
	return s.targetRelease(ctx, id, name, target, previous, pins)
}

func (s *Store) targetRelease(ctx context.Context, id, name, target, previous string, pins map[string]string) error {
	if !contracts.ValidHAFunctionName(name) || !nodeidentity.ValidFingerprint(target) || !nodeidentity.ValidFingerprint(previous) || target == previous {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := functionServer(ctx, tx, id); err != nil {
			return err
		}
		// An interrupted drain may only reverse its own change. A live
		// replacement must first restore its own gateway: the stopped gateway
		// is authority to replace only its original app.
		var allowed bool
		err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM ha_app_releases WHERE server_id=?1 AND name=?2)
 AND EXISTS(SELECT 1 FROM ha_function_versions WHERE server_id=?1 AND name=?2 AND sha256=?3 AND active=0)
 AND NOT EXISTS(SELECT 1 FROM ha_apps a JOIN ha_primaries p ON p.id=a.primary_id
   WHERE p.server_id=?1 AND a.state<>'stopped' AND (a.state<>'running' OR a.require_jwt=0))
 AND NOT EXISTS(SELECT 1 FROM ha_gateways g JOIN ha_primaries p ON p.id=g.primary_id WHERE p.server_id=?1 AND g.state<>'stopped' AND (g.local_only=0 OR g.state<>'running'))
 AND NOT EXISTS(SELECT 1 FROM ha_switches h JOIN ha_primaries p ON p.id=h.primary_id WHERE p.server_id=?1 AND h.state='switching')
 AND NOT EXISTS(SELECT 1 FROM ha_rollout_seats c JOIN ha_primaries p ON p.id=c.primary_id AND p.state='running'
   WHERE c.server_id=?1 AND c.drained_id<>'' AND
   (c.name<>?2 OR c.previous<>?3 OR c.target<>?4 OR EXISTS(
     SELECT 1 FROM ha_apps a JOIN ha_gateways g ON g.id=c.drained_id
     WHERE a.primary_id=c.primary_id AND a.seat=c.seat AND a.state<>'stopped'
       AND a.id<>json_extract(g.apps_json,'$[0].id'))))
 AND NOT EXISTS(SELECT 1 FROM ha_app_releases r JOIN ha_function_versions f USING(server_id,name,sha256)
   WHERE r.server_id=?1 AND f.active=0 AND (r.name<>?2 OR r.sha256<>?3))`, id, name, target, previous).Scan(&allowed)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrHAConflict
		}
		if pins != nil {
			var count int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM ha_rollout_seats WHERE server_id=?", id).Scan(&count); err != nil {
				return err
			}
			if count != len(pins) {
				return ErrHAConflict
			}
			for seat, gateway := range pins {
				var ok bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_rollout_seats c
 JOIN ha_primaries p ON p.id=c.primary_id AND p.state='running'
 JOIN ha_gateways g ON g.primary_id=c.primary_id AND g.seat=c.seat AND g.local_only=1
 WHERE c.server_id=? AND c.name=? AND c.previous=? AND c.target=? AND c.seat=? AND g.id=? AND
 ((c.drained_id='' AND g.state='running') OR (c.drained_id=g.id AND g.state='stopped')))`, id, name, target, previous, seat, gateway).Scan(&ok)
				if err != nil {
					return err
				}
				if !ok {
					return ErrHAConflict
				}
			}
		}
		if err := captureRollout(ctx, tx, id, name, target, previous); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO ha_release_change SELECT server_id,name,sha256,? FROM ha_function_versions WHERE server_id=? AND name=? AND sha256=? AND active=1`, target, id, name, previous)
		if err := haChanged(res, err); err != nil {
			return err
		}
		for i, digest := range []string{previous, target} {
			res, err = tx.ExecContext(ctx, "UPDATE ha_function_versions SET active=? WHERE server_id=? AND name=? AND sha256=?", i, id, name, digest)
			if err := haChanged(res, err); err != nil {
				return err
			}
		}
		res, err = tx.ExecContext(ctx, "DELETE FROM ha_release_change WHERE server_id=?", id)
		return haChanged(res, err)
	})
}

// A rollback while a seat is offline must retain that seat's restart intent.
func captureRollout(ctx context.Context, tx *sql.Tx, id, name, target, previous string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM ha_rollout_seats WHERE server_id=? AND
  (name<>? OR previous<>? OR target<>? OR primary_id NOT IN (SELECT id FROM ha_primaries WHERE state='running'))`, id, name, target, previous); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_rollout_seats SET previous=?,target=? WHERE server_id=?`, previous, target, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO ha_rollout_seats(server_id,primary_id,seat,name,previous,target,gateway)
 SELECT p.server_id,p.id,a.seat,?,?,?,EXISTS(SELECT 1 FROM ha_gateways g WHERE g.primary_id=p.id AND g.seat=a.seat AND g.local_only=1 AND g.state='running')
 FROM ha_apps a JOIN ha_primaries p ON p.id=a.primary_id WHERE p.server_id=? AND a.state='running'
 ON CONFLICT(server_id,seat) DO UPDATE SET gateway=max(gateway,excluded.gateway)`, name, previous, target, id)
	return err
}

type RolloutSeat struct {
	DrainedID string `json:"drainedId,omitempty"`
	Seat      string `json:"seat"`
	Name      string `json:"name"`
	Target    string `json:"target"`
	Previous  string `json:"previous"`
	Step      string `json:"step"`
}

// These are persisted control-plane observations, never a live health assertion.
func (s *Store) HARolloutSeats(ctx context.Context, id string) ([]RolloutSeat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.drained_id,c.seat,c.name,c.target,c.previous,CASE
 WHEN EXISTS(SELECT 1 FROM ha_switches h WHERE h.primary_id=p.id AND h.state='switching') THEN 'switching'
 WHEN g.state IS NOT NULL AND g.state<>'running' THEN 'check-gateway'
 WHEN a.id IS NULL THEN 'start-app'
 WHEN a.state<>'running' OR r.sha256 IS NULL THEN 'check-app'
 WHEN r.sha256<>c.target AND g.id IS NOT NULL THEN 'drain'
 WHEN r.sha256<>c.target THEN 'restart-app'
 WHEN c.gateway AND g.id IS NULL THEN 'restore-gateway'
 ELSE 'verify' END
 FROM ha_rollout_seats c JOIN ha_primaries p ON p.id=c.primary_id AND p.server_id=c.server_id AND p.state='running'
 JOIN ha_function_versions f ON f.server_id=c.server_id AND f.name=c.name AND f.sha256=c.target AND f.active=1
 LEFT JOIN ha_apps a ON a.primary_id=p.id AND a.seat=c.seat AND a.state<>'stopped'
 LEFT JOIN ha_app_releases r ON r.app_id=a.id AND r.name=c.name
 LEFT JOIN ha_gateways g ON g.primary_id=p.id AND g.seat=c.seat AND g.state<>'stopped'
 WHERE c.server_id=? ORDER BY c.seat`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RolloutSeat{}
	for rows.Next() {
		var v RolloutSeat
		if err := rows.Scan(&v.DrainedID, &v.Seat, &v.Name, &v.Target, &v.Previous, &v.Step); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
