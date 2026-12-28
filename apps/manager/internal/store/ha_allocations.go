package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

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
