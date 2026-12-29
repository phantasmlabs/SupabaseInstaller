package hapreflight

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"supabase-manager/internal/contracts"
)

type AppLogSeat struct {
	Seat     string               `json:"seat"`
	AppID    string               `json:"appId"`
	NodeID   string               `json:"nodeId"`
	Repeated int                  `json:"repeated,omitempty"`
	Counts   *contracts.HAAppLogs `json:"counts,omitempty"`
}
type appLogReader interface {
	AppLogs(context.Context, contracts.HAAppRequest) (contracts.HAAppLogs, error)
}

func (s Reservations) ApplicationLogs(ctx context.Context, id string) ([]AppLogSeat, error) {
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	rows, err := s.Store.HAApps(ctx)
	if err != nil {
		return nil, err
	}
	agent, ok := s.Agent.(appLogReader)
	out := make([]AppLogSeat, 0, 3)
	var wg sync.WaitGroup
	for _, a := range rows {
		if a.ServerID != id || a.State == "stopped" {
			continue
		}
		if len(out) >= 3 {
			wg.Wait()
			return nil, ErrAppChanged
		}
		out = append(out, AppLogSeat{Seat: a.Seat, AppID: a.ID, NodeID: a.NodeID})
		if !ok || a.State != "running" {
			continue
		}
		row := &out[len(out)-1]
		wg.Go(func() {
			req, _, err := s.appRequest(ctx, a, "check")
			if err != nil {
				return
			}
			counts, err := agent.AppLogs(ctx, req)
			if err != nil || !counts.Valid(a.Rest, a.Functions) {
				return
			}
			current, err := s.Store.HAApp(ctx, a.ID)
			if err == nil && current == a && ctx.Err() == nil {
				row.Counts = &counts
			}
		})
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b AppLogSeat) int { return strings.Compare(a.Seat, b.Seat) })
	deduplicateFunctionLogs(out)
	return out, nil
}

// Preserve the per-seat diagnostic counts. The aggregate subtracts only
// explicit event identities, in seat order, without exporting fingerprints.
func deduplicateFunctionLogs(rows []AppLogSeat) {
	seen := make(map[string]bool)
	for i, row := range rows {
		if row.Counts == nil {
			continue
		}
		for _, id := range row.Counts.Events {
			if seen[id] {
				rows[i].Repeated++
			}
			seen[id] = true
		}
		row.Counts.Events = nil
	}
}
