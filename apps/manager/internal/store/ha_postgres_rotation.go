package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
)

// Verified is the confirmed prefix of the nine ordered SQL reloads. Pending
// is the signed direction of an unconfirmed attempt, independent of the lease.
type PostgresCheckpoint struct {
	Joint                  bool
	Verified, Pending      int
	Revision, LeaseUntilNS int64
}

func (s *Store) PostgresCheckpoint(ctx context.Context, nextID string) (PostgresCheckpoint, error) {
	var p PostgresCheckpoint
	err := s.db.QueryRowContext(ctx, `SELECT verified,pending,revision,lease_until_ns,joint FROM ha_postgres_rotations WHERE next_id=?`, nextID).Scan(&p.Verified, &p.Pending, &p.Revision, &p.LeaseUntilNS, &p.Joint)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	return p, err
}

// ClaimPostgresReload records intent before calling the node. Recovery after
// a Manager crash must replay the same idempotent step, never its inverse.
func (s *Store) ClaimPostgresReload(ctx context.Context, pair contracts.HATrustRotation, p PostgresCheckpoint, direction int) (PostgresCheckpoint, error) {
	var claim PostgresCheckpoint
	if (direction != 1 && direction != -1) || p.Verified+direction < 0 || p.Verified+direction > 9 || p.Pending != 0 && p.Pending != direction {
		return claim, ErrHAConflict
	}
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		saved, err := readRotation(tx.QueryRowContext(ctx, rotationQuery+" WHERE t.id=?", pair.Next.ID))
		if err != nil {
			return err
		}
		if saved != pair || pair.Next.State != "installed" || pair.Digests == [3]string{} {
			return ErrHAConflict
		}
		if err := rotationInputs(ctx, tx, pair); err != nil {
			return err
		}
		// A reload must not race a committed group shutdown. A maintenance
		// hold alone still allows operators to finish reverting a rotation.
		var stopping bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ha_maintenance WHERE server_id=? AND shutdown=1)", pair.Next.ServerID).Scan(&stopping); err != nil {
			return err
		}
		if stopping {
			return ErrHAConflict
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO ha_postgres_rotations(next_id) VALUES(?) ON CONFLICT DO NOTHING", pair.Next.ID); err != nil {
			return err
		}
		now := time.Now()
		claim = PostgresCheckpoint{Joint: p.Joint, Verified: p.Verified, Pending: direction, Revision: p.Revision + 1, LeaseUntilNS: now.Add(90 * time.Second).UnixNano()}
		result, err := tx.ExecContext(ctx, `UPDATE ha_postgres_rotations SET pending=?,revision=revision+1,lease_until_ns=?,joint=?
    WHERE next_id=? AND verified=? AND pending=? AND revision=? AND lease_until_ns<=? AND (joint=? OR (verified=0 AND pending=0))`, direction, claim.LeaseUntilNS, p.Joint, pair.Next.ID, p.Verified, p.Pending, p.Revision, now.UnixNano(), p.Joint)
		return haChanged(result, err)
	})
	if err != nil {
		return PostgresCheckpoint{}, err
	}
	return claim, nil
}

// An ambiguous result releases the lease, but retains the pending direction.
// The revision changes even when the position does not, fencing late replies.
func (s *Store) FinishPostgresReload(ctx context.Context, nextID string, claim PostgresCheckpoint, confirmed bool) error {
	if claim.Pending == 0 || claim.LeaseUntilNS == 0 {
		return ErrHAConflict
	}
	position, pending := claim.Verified, claim.Pending
	if confirmed {
		position += pending
		pending = 0
	}
	result, err := s.db.ExecContext(ctx, `UPDATE ha_postgres_rotations SET verified=?,pending=?,revision=revision+1,lease_until_ns=0
 WHERE next_id=? AND verified=? AND pending=? AND revision=? AND lease_until_ns=? AND lease_until_ns>? AND joint=?`, position, pending, nextID, claim.Verified, claim.Pending, claim.Revision, claim.LeaseUntilNS, time.Now().UnixNano(), claim.Joint)
	return haChanged(result, err)
}
