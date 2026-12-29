package store

import (
	"context"
	"database/sql"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

var rotationKind = haDeliveryKind{table: "ha_trust_rotations", initial: "installing", complete: "installed", expiring: true}
var rotationQuery = rotationKind.queryExtra(",t.current_id,t.a_pin,t.b_pin,t.c_pin")

func readRotation(row interface{ Scan(...any) error }) (contracts.HATrustRotation, error) {
	var r contracts.HATrustRotation
	v, err := rotationKind.scan(row, &r.CurrentID, &r.Digests[0], &r.Digests[1], &r.Digests[2])
	if err != nil {
		return contracts.HATrustRotation{}, err
	}
	r.Next = v.receipt.trust()
	return r, nil
}

func (s *Store) HATrustRotation(ctx context.Context, nextID string) (contracts.HATrustRotation, error) {
	return readRotation(s.db.QueryRowContext(ctx, rotationQuery+" WHERE t.id=?", nextID))
}
func (s *Store) HATrustRotations(ctx context.Context) ([]contracts.HATrustRotation, error) {
	rows, err := s.db.QueryContext(ctx, rotationQuery+" WHERE t.state<>'removed' ORDER BY t.created_at_ns DESC,t.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HATrustRotation{}
	for rows.Next() {
		r, err := readRotation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// The running cluster may already occupy the planned ports. Pin the current
// certificate deployment and actual enrolled generations instead of probing
// those ports for availability.
func rotationInputs(ctx context.Context, tx *sql.Tx, r contracts.HATrustRotation) error {
	return checkRotationInputs(ctx, tx, r, false)
}

func handoffInputs(ctx context.Context, tx *sql.Tx, r contracts.HATrustRotation) error {
	var terminal bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ha_postgres_rotations WHERE next_id=? AND joint=1 AND verified=9 AND pending=0)", r.Next.ID).Scan(&terminal); err != nil {
		return err
	}
	return checkRotationInputs(ctx, tx, r, terminal)
}

func checkRotationInputs(ctx context.Context, tx *sql.Tx, r contracts.HATrustRotation, terminal bool) error {
	record, err := trustKind.scan(tx.QueryRowContext(ctx, trustKind.query()+" WHERE t.id=?", r.CurrentID))
	if err != nil {
		return err
	}
	cur := record.receipt
	n := r.Next
	now := time.Now()
	if cur.State != "installed" || !rotationKind.valid(trustDelivery(n), record.server) || !n.ExpiresAt.After(cur.ExpiresAt) || n.CreatedAt.Before(cur.UpdatedAt) || n.UpdatedAt.After(now) {
		return ErrHAConflict
	}
	if n.State == "removing" || n.State == "removed" {
		return nil
	}
	if !cur.ExpiresAt.After(now) && !terminal {
		return ErrHAConflict
	}
	for _, m := range record.server.Members {
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_nodes WHERE id=? AND generation=? AND state='active' AND capability_version>=2 AND last_seen_ns>? AND last_seen_ns<=?)`, m.NodeID, m.Generation, now.Add(-haSampleLifetime).UnixNano(), now.UnixNano()).Scan(&active); err != nil {
			return err
		}
		if !active {
			return ErrHAConflict
		}
	}
	return nil
}

func (s *Store) BeginHATrustRotation(ctx context.Context, r contracts.HATrustRotation) error {
	n := r.Next
	if n.State != "installing" || r.Digests != [3]string{} {
		return ErrHAConflict
	}
	for _, m := range n.Members {
		if m.State != "pending" {
			return ErrHAConflict
		}
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAEnrollment(ctx, tx, n.ServerID); err != nil {
			return err
		}
		if err := rotationInputs(ctx, tx, r); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO ha_trust_rotations(id,current_id,server_id,manifest_sha256,state,created_at_ns,updated_at_ns,expires_at_ns,a_sha256,b_sha256,c_sha256,a_state,b_state,c_state)
 VALUES(?,?,?,?,'installing',?,?,?,?,?,?,'pending','pending','pending') ON CONFLICT DO NOTHING`, n.ID, r.CurrentID, n.ServerID, n.ManifestSHA256, n.CreatedAt.UnixNano(), n.UpdatedAt.UnixNano(), n.ExpiresAt.UnixNano(), n.Members[0].SHA256, n.Members[1].SHA256, n.Members[2].SHA256)
		return haChanged(res, err)
	})
}

// Updates include all prior progress in the CAS. A verified overlap can never
// have its digests replaced, even when a late RPC finishes after a retry.
func (s *Store) UpdateHATrustRotation(ctx context.Context, before, after contracts.HATrustRotation) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		saved, err := readRotation(tx.QueryRowContext(ctx, rotationQuery+" WHERE t.id=?", before.Next.ID))
		if err != nil {
			return err
		}
		if saved != before || before.CurrentID != after.CurrentID {
			return ErrHAConflict
		}
		n := after.Next
		if before.Digests != after.Digests {
			if before.Digests != [3]string{} || before.Next.State != "installed" || n != before.Next {
				return ErrHAConflict
			}
			for _, pin := range after.Digests {
				if !nodeidentity.ValidFingerprint(pin) {
					return ErrHAConflict
				}
			}
		} else if !rotationKind.validUpdate(trustDelivery(before.Next), trustDelivery(n)) {
			return ErrHAConflict
		}
		if err := rotationInputs(ctx, tx, after); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE ha_trust_rotations SET state=?,updated_at_ns=?,a_state=?,b_state=?,c_state=?,a_pin=?,b_pin=?,c_pin=? WHERE id=?`, n.State, n.UpdatedAt.UnixNano(), n.Members[0].State, n.Members[1].State, n.Members[2].State, after.Digests[0], after.Digests[1], after.Digests[2], n.ID)
		return haChanged(res, err)
	})
}

// DueHATrustCandidates only selects serving runs. A staged pair awaiting
// operator review is not renewed again; retry a lost overlap receipt.
func (s *Store) DueHATrustCandidates(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id FROM ha_trusts t

 LEFT JOIN ha_trust_rotations r ON r.current_id=t.id AND r.state<>'removed'
 WHERE t.state='installed' AND t.expires_at_ns>? AND t.expires_at_ns<=?
 AND (EXISTS(SELECT 1 FROM ha_dcs d WHERE d.trust_id=t.id AND d.server_id=t.server_id AND d.state='running')
 OR EXISTS(SELECT 1 FROM ha_trust_handoffs h WHERE h.next_id=t.id AND h.run_id IS NULL))
 AND (r.id IS NULL OR (r.state='installed' AND r.a_pin=''))
 AND NOT EXISTS(SELECT 1 FROM ha_maintenance h WHERE h.server_id=t.server_id)
 ORDER BY t.expires_at_ns,t.id`, now.UnixNano(), now.Add(6*time.Hour).UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RequestHATrustRevocation commits authorization for the two exact
// generations in one statement. Cleanup blocks further enrollments and
// shutdown blocks SQL reloads until all removals have been acknowledged.
func (s *Store) RequestHATrustRevocation(ctx context.Context, j HAShutdown, current, next string) error {
	return haChanged(s.db.ExecContext(ctx, `UPDATE ha_maintenance SET shutdown=1,cleanup=1
 WHERE server_id=? AND id=? AND run_id=? AND EXISTS (
 SELECT 1 FROM ha_dcs d JOIN ha_trusts t ON t.id=d.trust_id AND t.server_id=d.server_id
 JOIN ha_trust_rotations r ON r.current_id=t.id AND r.server_id=t.server_id
 WHERE d.id=ha_maintenance.run_id AND d.server_id=ha_maintenance.server_id
 AND d.state IN ('running','stopping','stopped') AND t.id=? AND r.id=?
 AND NOT EXISTS(SELECT 1 FROM ha_trust_handoffs h WHERE h.current_id=t.id)
 AND (r.state IN ('installed','removing') OR (ha_maintenance.cleanup=1 AND r.state='removed'))
 AND NOT EXISTS(SELECT 1 FROM ha_postgres_rotations p WHERE p.next_id=r.id AND (p.pending<>0 OR p.verified<>0))
 AND NOT EXISTS(SELECT 1 FROM ha_trusts x WHERE x.server_id=d.server_id AND x.id<>t.id AND x.state<>'removed')
 AND NOT EXISTS(SELECT 1 FROM ha_trust_rotations x WHERE x.server_id=d.server_id AND x.id<>r.id AND x.state<>'removed'))`, j.Server, j.Hold, j.Run, current, next))
}
