package hapreflight

import (
	"context"
	"time"

	"supabase-manager/internal/contracts"
)

// WriterRoutes is a point-in-time observation. Only return a reusable host
// list when every allocated proxy has verified the same leader.
type WriterRoutes struct {
	Writer
	Hosts     []string  `json:"hosts"`
	IDs       []string  `json:"ids"`
	CheckedAt time.Time `json:"checkedAt"`
}

func (s Reservations) WriterRoutes(ctx context.Context, id string) (WriterRoutes, error) {
	var zero WriterRoutes
	before, err := s.currentSwitch(ctx, id)
	if err != nil {
		return zero, err
	}
	leader, err := s.Writer(ctx, id)
	if err != nil {
		return zero, err
	}
	server, err := s.Store.HAServer(ctx, leader.ServerID)
	if err != nil {
		return zero, err
	}
	rows, err := s.Store.HAWriters(ctx)
	if err != nil {
		return zero, err
	}
	bySeat := map[string]contracts.HAWriter{}
	for _, row := range rows {
		if row.PrimaryID != id {
			continue
		}
		if row.State != "running" || bySeat[row.Seat].ID != "" {
			return zero, ErrWriterChanged
		}
		bySeat[row.Seat] = row
	}
	result := WriterRoutes{Writer: leader}
	for i, m := range server.Members {
		if m.Ports["writer"] <= 0 {
			continue
		}
		row, ok := bySeat[m.Seat]
		if !ok || row.NodeID != m.NodeID || row.SystemID != leader.SystemID || row.ServerID != leader.ServerID || row.Seat != string(rune('A'+i)) {
			return zero, ErrWriterChanged
		}
		checked, err := s.VerifyWriter(ctx, row.ID)
		if err != nil || checked != row {
			return zero, ErrWriterChanged
		}
		result.Hosts = append(result.Hosts, "writer-"+string(rune('a'+i)))
		result.IDs = append(result.IDs, row.ID)
	}
	if len(result.Hosts) < 2 || len(result.Hosts) != len(bySeat) {
		return zero, ErrWriterChanged
	}
	current, err := s.Store.HAWriters(ctx)
	if err != nil {
		return zero, err
	}
	for _, row := range current {
		if row.PrimaryID != id {
			continue
		}
		if old, ok := bySeat[row.Seat]; !ok || row != old {
			return zero, ErrWriterChanged
		}
		delete(bySeat, row.Seat)
	}
	if after, err := s.currentSwitch(ctx, id); err != nil || before != after || len(bySeat) != 0 {
		return zero, ErrWriterChanged
	}
	result.CheckedAt = time.Now().UTC()
	return result, nil
}
