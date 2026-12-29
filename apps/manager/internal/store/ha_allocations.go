package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

// WithHAAllocation excludes only this permanent claim from a planning port
// probe. Writes ignore this context, including when the reservation ID matches.
func WithHAAllocation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, haClaimKey{}, haClaim{id: id, allocated: true})
}

// AllocateHA pins the original claims in place. The stage cleanup intent is
// committed with the allocation, so a crash never loses the cleanup work.
func (s *Store) AllocateHA(ctx context.Context, r contracts.HAReservation, stage contracts.HAStage, allocation contracts.HAAllocation) error {
	if stage.State != "staged" || stage.ReservationID != r.ID || allocation.ID != r.ID || allocation.StageID != stage.ID ||
		allocation.State != "allocated" || r.Plan.SourceProjectID != "" || r.Plan.RecoveryPointID != "" ||
		habootstrap.ValidateAllocation(allocation) != nil {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		saved, snapshot, err := readHAStage(ctx, tx, stage.ID)
		if err != nil {
			return err
		}
		if !sameHAStage(saved, stage) {
			return ErrHAConflict
		}
		original, err := checkHAReservationTx(ctx, tx, r)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(original, snapshot) {
			return ErrHAConflict
		}
		// The current sample fences capacity and node changes. Use the
		// original immutable evidence to reproduce the exact staged artifacts.
		expected, err := habootstrap.NewAllocation(original, saved, allocation.CreatedAt)
		if err != nil || expected.ConfigSHA256 != allocation.ConfigSHA256 {
			return ErrHAConflict
		}
		raw, err := json.Marshal(expected)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if !saved.ExpiresAt.After(now) {
			return ErrNotFound
		}
		if expected.CreatedAt.After(now) {
			return ErrHAConflict
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_allocations(id,stage_id,active_reservation_id,state,created_at_ns,snapshot_json)
 VALUES(?,?,?,'allocated',?,?) ON CONFLICT DO NOTHING`, r.ID, saved.ID, r.ID, expected.CreatedAt.UnixNano(), string(raw))
		if err = haChanged(result, err); err != nil {
			return err
		}
		result, err = tx.ExecContext(ctx, `UPDATE ha_stages SET state='discarding',updated_at_ns=?
 WHERE id=? AND reservation_id=? AND state='staged' AND updated_at_ns=? AND expires_at_ns>?`,
			now.UnixNano(), saved.ID, r.ID, saved.UpdatedAt.UnixNano(), time.Now().UnixNano())
		return haChanged(result, err)
	})
}

const allocationColumns = "id,stage_id,state,created_at_ns,snapshot_json"

func scanHAAllocation(row interface{ Scan(...any) error }) (contracts.HAAllocation, error) {
	var a contracts.HAAllocation
	var id, stage, state, raw string
	var created int64
	err := row.Scan(&id, &stage, &state, &created, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	return decodeHAAllocation(id, stage, state, created, raw)
}

func decodeHAAllocation(id, stage, state string, created int64, raw string) (contracts.HAAllocation, error) {
	var a contracts.HAAllocation
	// The immutable copy always describes the moment of allocation. The
	// release only changes the indexed state and drops the lease reference.
	if json.Unmarshal([]byte(raw), &a) != nil || a.State != "allocated" || a.ID != id || a.StageID != stage || a.CreatedAt.UnixNano() != created {
		return contracts.HAAllocation{}, ErrHAConflict
	}
	a.State = state
	if habootstrap.ValidateAllocation(a) != nil {
		return contracts.HAAllocation{}, ErrHAConflict
	}
	return a, nil
}

func readHAAllocation(ctx context.Context, db rowQuerier, id string) (contracts.HAAllocation, error) {
	return scanHAAllocation(db.QueryRowContext(ctx, `SELECT `+allocationColumns+` FROM ha_allocations WHERE id=?`, id))
}

// HAAllocation also returns the released record so a retry can distinguish
// an already completed release from an unknown ID.
func (s *Store) HAAllocation(ctx context.Context, id string) (contracts.HAAllocation, error) {
	return readHAAllocation(ctx, s.db, id)
}

func (s *Store) HAAllocations(ctx context.Context) ([]contracts.HAAllocation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+allocationColumns+` FROM ha_allocations WHERE state='allocated' ORDER BY created_at_ns DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAAllocation{}
	for rows.Next() {
		a, err := scanHAAllocation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CheckHAAllocation uses current evidence and the original budget. A check
// never renews a lease, writes a claim or changes the allocation snapshot.
func (s *Store) CheckHAAllocation(ctx context.Context, id string, report contracts.HAPreflightReport) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		a, err := readHAAllocation(ctx, tx, id)
		if err != nil {
			return err
		}
		return checkHAAllocationTx(ctx, tx, a, report)
	})
}

func checkHAAllocationTx(ctx context.Context, tx *sql.Tx, a contracts.HAAllocation, report contracts.HAPreflightReport) error {
	if a.State != "allocated" {
		return ErrNotFound
	}
	original, err := scanHAReservation(tx.QueryRowContext(ctx, `SELECT `+reservationColumns+` FROM ha_claims WHERE id=? AND allocated`, a.ID))
	if err != nil {
		return err
	}
	r := original
	r.Plan, r.Report = a.Plan, report
	if !sameHAEvidence(original, r) {
		return ErrHAConflict
	}
	return checkHA(ctx, tx, r, haClaim{id: a.ID, allocated: true}, time.Now().UTC())
}

func (s *Store) ReleaseHAAllocation(ctx context.Context, id string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		a, err := readHAAllocation(ctx, tx, id)
		if err != nil || a.State == "released" {
			return err
		}
		server, _, err := readHAServer(ctx, tx, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil && server.State != "retired" {
			return ErrHAConflict
		}
		stage, _, err := readHAStage(ctx, tx, a.StageID)
		if err != nil {
			return err
		}
		if stage.State != "discarded" || stage.ReservationID != id {
			return ErrHAConflict
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_allocations SET state='released',active_reservation_id=NULL
 WHERE id=? AND state='allocated'`, id)
		if err = haChanged(result, err); err != nil {
			return err
		}
		// ON DELETE CASCADE removes all three budgets and their ports.
		result, err = tx.ExecContext(ctx, `DELETE FROM ha_reservations WHERE id=?`, id)
		return haChanged(result, err)
	})
}
