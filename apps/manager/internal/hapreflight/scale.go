package hapreflight

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haedge"
)

type ScaleBatch struct {
	EdgeCount int           `json:"edgeCount"`
	Seats     []ScaleMember `json:"seats"`
}
type ScaleMember struct {
	Seat      string `json:"seat"`
	Gateway   string `json:"gateway"`
	Rest      int    `json:"rest"`
	Functions int    `json:"functions"`
}

type scaleStore interface {
	HAScale(context.Context, string) (store.ScaleCheckpoint, error)
	CommitHAScale(context.Context, string, store.ScaleCheckpoint, store.ScaleCheckpoint, []contracts.HAGateway, bool) error
}

func (b ScaleBatch) valid() bool {
	if b.EdgeCount < 1 || b.EdgeCount > 2 || len(b.Seats) < 2 || len(b.Seats) > 3 {
		return false
	}
	prev := ""
	seen := map[string]bool{}
	for _, m := range b.Seats {
		if len(m.Seat) != 1 || !strings.Contains("ABC", m.Seat) || prev >= m.Seat || len(m.Gateway) != 32 || strings.Trim(m.Gateway, "0123456789abcdef") != "" || seen[m.Gateway] || m.Rest < 1 || m.Rest > 100 || m.Functions < 1 || m.Functions > 100 {
			return false
		}
		prev = m.Seat
		seen[m.Gateway] = true
	}
	return true
}

func (s Reservations) PendingScaleBatch(ctx context.Context, id string) (*ScaleBatch, error) {
	db, ok := s.Store.(scaleStore)
	if !ok {
		return nil, store.ErrHAConflict
	}
	c, err := db.HAScale(ctx, id)
	if err != nil || c.Request == "" {
		return nil, err
	}
	var b ScaleBatch
	if json.Unmarshal([]byte(c.Request), &b) != nil || !b.valid() {
		return nil, store.ErrHAConflict
	}
	return &b, nil
}

func (s Reservations) RunScaleBatch(ctx context.Context, id string, b ScaleBatch) error {
	return s.runScaleBatch(ctx, id, b, nil)
}

func (s Reservations) runScaleBatch(ctx context.Context, id string, b ScaleBatch, edge *haedge.Group) error {
	if !b.valid() {
		return ErrInvalid
	}
	db, ok := s.Store.(scaleStore)
	if !ok {
		return store.ErrHAConflict
	}
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return err
	}
	if server.ID != id || server.AllocationID != id || server.State != "prepared" {
		return store.ErrHAConflict
	}
	seats := ""
	for _, m := range b.Seats {
		member := server.Members[m.Seat[0]-'A']
		if member.Seat != m.Seat || m.Rest > member.Replicas["postgrest"] || m.Functions > member.Replicas["functions"] {
			return store.ErrHAConflict
		}
		seats += m.Seat
	}
	a, err := s.Store.HAAllocation(ctx, server.AllocationID)
	if err != nil || a.ID != server.AllocationID {
		return store.ErrHAConflict
	}
	second := os.Getenv("HA_EDGE_SECOND_DIR")
	if (second != "") != (b.EdgeCount == 2) {
		return ErrRolloutEdge
	}
	if edge == nil {
		edge, err = haedge.OpenGroup(ctx, os.Getenv("HA_EDGE_DIR"), second, id, seats)
		if err != nil {
			return ErrRolloutEdge
		}
		defer edge.Close()
	}
	releases, err := s.activeReleases(ctx, id)
	if err != nil {
		return err
	}
	for _, r := range releases {
		src, e := s.functionSource(ctx, id, r.Name, r.SHA256)
		clear(src)
		if e != nil {
			return e
		}
	}
	read := func() (map[string]contracts.HAGateway, error) {
		current, e := s.activeReleases(ctx, id)
		if e != nil || !sameReleases(current, releases) {
			return nil, store.ErrHAConflict
		}
		rows, e := s.Store.HAGateways(ctx)
		if e != nil {
			return nil, e
		}
		live := map[string]contracts.HAGateway{}
		for _, g := range rows {
			if g.ServerID != id {
				continue
			}
			if live[g.Seat].ID != "" || !g.LocalOnly || len(g.Apps) != 1 || g.Apps[0].Seat != g.Seat {
				return nil, store.ErrHAConflict
			}
			if g.State == "running" {
				if _, e := s.VerifyGateway(ctx, g.ID); e != nil {
					return nil, ErrGatewayChanged
				}
				pin, e := s.Store.HAAppReleases(ctx, g.Apps[0].ID)
				if e != nil || !sameReleases(pin, releases) || checkBatchServices(server, g.Apps) != nil {
					return nil, ErrAppChanged
				}
			}
			live[g.Seat] = g
		}
		return live, nil
	}
	replace := func(m ScaleMember, c store.ScaleCheckpoint, peers []contracts.HAGateway) error {
		old, e := s.Store.HAGateway(ctx, m.Gateway)
		if e != nil || old.PrimaryID != c.Primary || old.ServerID != id || old.Seat != m.Seat || !old.LocalOnly || len(old.Apps) != 1 {
			return store.ErrHAConflict
		}
		if old.State == "stopping" {
			if e = s.stopGateway(ctx, old); e != nil {
				return e
			}
		} else if old.State != "stopped" {
			return store.ErrHAConflict
		}
		// Re-check every remaining peer after the gateway has stopped.
		for _, p := range peers {
			if _, e = s.VerifyGateway(ctx, p.ID); e != nil {
				return ErrGatewayChanged
			}
		}
		if e = db.CommitHAScale(ctx, id, c, c, peers, true); e != nil {
			return e
		}
		if e = s.StopApp(ctx, old.Apps[0].ID); e != nil {
			return e
		}
		app, _, e := s.startSizedApp(ctx, id, m.Seat, &releases, c.Primary, m.Rest, m.Functions)
		if e != nil {
			return e
		}
		_, _, e = s.startGateway(ctx, id, m.Seat, true, &app)
		return e
	}
	return walkScale(ctx, id, b, db, edge, a.Plan.Services, read, replace)
}

// At most three seats are eligible. Search their possible orders before the
// first hold so growth can make room for shrinkage on another seat.
func scaleOrder(live map[string]contracts.HAGateway, targets []ScaleMember, services []contracts.HAServicePlan) ([]ScaleMember, bool) {
	if len(targets) == 0 {
		for seat := range live {
			if !enoughCapacity(live, seat, services) {
				return nil, false
			}
		}
		return nil, true
	}
	for i, m := range targets {
		g := live[m.Seat]
		if len(g.Apps) != 1 {
			continue
		}
		a := g.Apps[0]
		change := a.Rest != m.Rest || a.Functions != m.Functions
		if change && !enoughCapacity(live, m.Seat, services) {
			continue
		}
		updated := g
		a.Rest, a.Functions = m.Rest, m.Functions
		updated.Apps = []contracts.HAApp{a}
		live[m.Seat] = updated
		order, ok := scaleOrder(live, slices.Delete(slices.Clone(targets), i, i+1), services)
		live[m.Seat] = g
		if ok {
			if change {
				order = append([]ScaleMember{m}, order...)
			}
			return order, true
		}
	}
	return nil, false
}

func walkScale(ctx context.Context, id string, b ScaleBatch, db scaleStore, edge rolloutEdge, services []contracts.HAServicePlan, read func() (map[string]contracts.HAGateway, error), replace func(ScaleMember, store.ScaleCheckpoint, []contracts.HAGateway) error) error {
	raw, _ := json.Marshal(b)
	c, err := db.HAScale(ctx, id)
	if err != nil {
		return err
	}
	if c.Request != "" && c.Request != string(raw) {
		return store.ErrHAConflict
	}
	// Each seat advances through approval, drain, replacement, rebind, release.
	for pass := 0; pass < 6*len(b.Seats)+1; pass++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		live, err := read()
		if err != nil {
			return err
		}
		next := c
		held := edge.Held()
		if held != "" && held != c.Held || c.Drained && held == "" {
			return ErrRolloutEdge
		}
		var active ScaleMember
		var verified, peers []contracts.HAGateway
		for _, m := range b.Seats {
			i := m.Seat[0] - 'A'
			if c.Request == "" {
				next.Current[i] = m.Gateway
			}
			if m.Seat == c.Held {
				active = m
			}
			g, ok := live[m.Seat]
			if c.Drained && m.Seat == c.Held && (!ok || g.ID == m.Gateway && g.State == "stopping") {
				continue
			}
			if next.Primary == "" {
				next.Primary = g.PrimaryID
			}
			if !ok || g.PrimaryID == "" || g.PrimaryID != next.Primary || g.State != "running" || g.ServerID != id || g.Seat != m.Seat || !g.LocalOnly || len(g.Apps) != 1 {
				return store.ErrHAConflict
			}
			if c.Drained && m.Seat == c.Held {
				if g.ID == m.Gateway {
					return store.ErrHAConflict
				}
				next.Current[i] = g.ID
			}
			if next.Current[i] != g.ID || g.ID != m.Gateway && (g.Apps[0].Rest != m.Rest || g.Apps[0].Functions != m.Functions) {
				return store.ErrHAConflict
			}
			verified = append(verified, g)
			if m.Seat != c.Held {
				peers = append(peers, g)
			}
		}
		expected := len(b.Seats)
		if c.Drained && live[c.Held].ID == "" {
			expected--
		}
		if len(live) != expected || c.Held != "" && active.Seat == "" {
			return store.ErrHAConflict
		}
		if c.Held == "" {
			order, ok := scaleOrder(live, b.Seats, services)
			if !ok {
				return ErrRolloutCapacity
			}
			if len(order) == 0 {
				if c.Request == "" {
					return nil
				}
				return db.CommitHAScale(ctx, id, c, store.ScaleCheckpoint{}, verified, false)
			}
			next.Request = string(raw)
			next.Held = order[0].Seat
		} else if c.Drained && len(verified) == len(b.Seats) {
			next.Drained = false
		} else if live[c.Held].ID != "" && live[c.Held].ID != active.Gateway {
			if held != "" && edge.Release(c.Held) != nil {
				return ErrRolloutEdge
			}
			next.Held = ""
		} else {
			if !enoughCapacity(live, c.Held, services) {
				return ErrRolloutCapacity
			}
			if edge.Hold(c.Held) != nil {
				return ErrRolloutEdge
			}
			if c.Drained {
				if err := replace(active, c, peers); err != nil {
					return err
				}
				continue
			}
			// Drain may take tens of seconds. Verify all receipts again before stop.
			fresh, e := read()
			if e != nil {
				return e
			}
			if len(fresh) != len(verified) {
				return ErrGatewayChanged
			}
			for _, g := range verified {
				if fresh[g.Seat].ID != g.ID || fresh[g.Seat].State != "running" {
					return ErrGatewayChanged
				}
			}
			next.Drained = true
		}
		if err := db.CommitHAScale(ctx, id, c, next, verified, false); err != nil {
			return err
		}
		c = next
	}
	return store.ErrHAConflict
}
