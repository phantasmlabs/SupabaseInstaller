package store

import (
	"context"
	"database/sql"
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
