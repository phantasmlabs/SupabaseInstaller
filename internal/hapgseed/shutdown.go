package hapgseed

import (
	"context"
	"supabase-manager/internal/contracts"
	"time"
)

// ConfirmShutdown permits only read-only inspection of an already stopped
// primary. No certificate is used or mounted, even after trust expiry.
func (r Runner) ConfirmShutdown(ctx context.Context, q contracts.HAPrimaryRequest) error {
	if q.Action != "stop" || !q.ValidAt(time.Now()) {
		return unavailable
	}
	seed := contracts.HASeedRequest{ID: q.SeedID, DCS: q.DCS, Action: "check"}
	id, err := r.execute(ctx, seed, docker, q.ValidAt)
	if err != nil || id != q.SystemID {
		return unavailable
	}
	return nil
}
