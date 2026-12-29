package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"supabase-manager/internal/contracts"
)

func (s *Store) HATrustHandoff(ctx context.Context, j HAShutdown, current, next string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_trust_handoffs h
 JOIN ha_maintenance m ON m.id=h.hold_id AND m.run_id=h.run_id
 WHERE m.server_id=? AND h.hold_id=? AND h.run_id=? AND h.current_id=? AND h.next_id=?)`,
		j.Server, j.Hold, j.Run, current, next).Scan(&found)
	return found, err
}

// BeginHATrustHandoff reserves a verified candidate while the old trust is
// removed. This call never authorizes a shutdown or restart on its own.
func (s *Store) BeginHATrustHandoff(ctx context.Context, j HAShutdown, pair contracts.HATrustRotation, server contracts.HAServer, report contracts.HAPreflightReport) error {
	if server.ID != j.Server || pair.Next.ServerID != j.Server || pair.Next.State != "installed" || pair.Digests == [3]string{} || !pair.Next.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		saved, err := readRotation(tx.QueryRowContext(ctx, rotationQuery+" WHERE t.id=?", pair.Next.ID))
		if err != nil {
			return err
		}
		if saved != pair {
			return ErrHAConflict
		}
		if err = handoffInputs(ctx, tx, pair); err != nil {
			return err
		}
		a, err := matchPreparedServer(ctx, tx, server)
		if err != nil {
			return err
		}
		if err = checkHAServerTx(ctx, tx, a, server.Slug, report); err != nil {
			return err
		}
		raw, err := json.Marshal(report)
		if err != nil {
			return err
		}
		if err = haChanged(tx.ExecContext(ctx, `UPDATE ha_maintenance SET cleanup=1
   WHERE server_id=? AND id=? AND run_id=? AND shutdown=1 AND cleanup=0
   AND EXISTS(SELECT 1 FROM ha_dcs d WHERE d.id=ha_maintenance.run_id AND d.server_id=ha_maintenance.server_id AND d.trust_id=? AND d.state='stopped')
   AND NOT EXISTS(SELECT 1 FROM ha_postgres_rotations p WHERE p.next_id=? AND (p.pending<>0 OR (p.verified<>0 AND NOT (p.verified=9 AND p.joint=1))))`, j.Server, j.Hold, j.Run, pair.CurrentID, pair.Next.ID)); err != nil {
			return err
		}
		return haChanged(tx.ExecContext(ctx, `INSERT INTO ha_trust_handoffs(current_id,next_id,run_id,hold_id,report_json) VALUES(?,?,?,?,?)`, pair.CurrentID, pair.Next.ID, j.Run, j.Hold, string(raw)))
	})
}

// A dedicated host has no managed DCS run to stop. Use the immutable
// installation report and require the joint nine-step receipt instead.
func (s *Store) BeginJointTrustHandoff(ctx context.Context, pair contracts.HATrustRotation) error {
	if pair.Next.State != "installed" || pair.Digests == [3]string{} || !pair.Next.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		saved, err := readRotation(tx.QueryRowContext(ctx, rotationQuery+" WHERE t.id=?", pair.Next.ID))
		if err != nil {
			return err
		}
		if saved != pair {
			return ErrHAConflict
		}
		if err = handoffInputs(ctx, tx, pair); err != nil {
			return err
		}
		if err = haChanged(tx.ExecContext(ctx, `INSERT INTO ha_trust_handoffs(current_id,next_id,report_json)
 SELECT t.id,p.next_id,t.fresh_report_json FROM ha_trusts t JOIN ha_postgres_rotations p ON p.next_id=?
 WHERE t.id=? AND p.joint=1 AND p.verified=9 AND p.pending=0
 AND NOT EXISTS(SELECT 1 FROM ha_dcs WHERE server_id=t.server_id AND state<>'stopped')
 AND NOT EXISTS(SELECT 1 FROM ha_maintenance WHERE server_id=t.server_id)`, pair.Next.ID, pair.CurrentID)); err != nil {
			return err
		}
		return haChanged(tx.ExecContext(ctx, "UPDATE ha_trusts SET state='removing',updated_at_ns=? WHERE id=? AND state='installed'", time.Now().UnixNano(), pair.CurrentID))
	})
}

func (s *Store) JointTrustHandoff(ctx context.Context, current, next string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ha_trust_handoffs WHERE current_id=? AND next_id=? AND run_id IS NULL)", current, next).Scan(&found)
	return found, err
}

// An expired generation can still be mounted by an independently operated
// service. Keep both generations during a reload and the serving copy after it.
func (s *Store) TrustPinnedByReload(ctx context.Context, id string) (bool, error) {
	var pinned bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM ha_trust_handoffs h WHERE h.next_id=?
 UNION ALL SELECT 1 FROM ha_trust_rotations r JOIN ha_postgres_rotations p ON p.next_id=r.id
 WHERE r.current_id=? AND r.state='installed' AND (p.verified<>0 OR p.pending<>0))`, id, id).Scan(&pinned)
	return pinned, err
}
