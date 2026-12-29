package hapreflight

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haedge"
)

const autoInterval = 10 * time.Second
const autoCooldown = 90 * time.Second

// Each nonzero target is the measured useful RPS per replica for this
// deployment. Zero leaves that service under manual control.
type AutoscalePolicy struct {
	Server          string
	Rest, Functions int
}

func ReadAutoscalePolicy(get func(string) string) (AutoscalePolicy, error) {
	p := AutoscalePolicy{Server: get("HA_AUTOSCALE_SERVER")}
	for name, dst := range map[string]*int{"HA_AUTOSCALE_REST_RPS": &p.Rest, "HA_AUTOSCALE_FUNCTIONS_RPS": &p.Functions} {
		v := get(name)
		if v == "" {
			continue
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n > haedge.MaxProjectRPS {
			return AutoscalePolicy{}, ErrInvalid
		}
		*dst = int(n)
	}
	if p.Rest == 0 && p.Functions == 0 {
		return AutoscalePolicy{}, nil
	}
	if len(p.Server) != 32 || strings.Trim(p.Server, "0123456789abcdef") != "" || get("HA_EDGE_DIR") == "" {
		return AutoscalePolicy{}, ErrInvalid
	}
	return p, nil
}

type autoscaleHistory struct {
	previous  []haedge.LoadSnapshot
	layout    ScaleBatch
	at, next  time.Time
	high, low [2]int
}

func (h *autoscaleHistory) reset() {
	h.previous = nil
	h.high, h.low = [2]int{}, [2]int{}
}

// Only consecutive complete windows count. Reset on restarts, rollouts,
// unavailable seats, counter rollback or an unexpectedly slow poll.
func (h *autoscaleHistory) observe(now time.Time, p AutoscalePolicy, layout ScaleBatch, loads []haedge.LoadSnapshot) [2]int {
	var direction [2]int
	if len(loads) != layout.EdgeCount || !layout.valid() || now.Before(h.next) {
		h.reset()
		return direction
	}
	elapsed := now.Sub(h.at)
	valid := elapsed >= autoInterval/2 && elapsed <= autoInterval*2 && len(h.previous) == len(loads) && slices.Equal(layout.Seats, h.layout.Seats)
	var ok, failed, active [2]uint64
	if valid {
		for j, current := range loads {
			prev := h.previous[j]
			if current.Epoch <= 0 || current.Epoch != prev.Epoch {
				valid = false
				break
			}
			for i, s := range []haedge.ServiceLoad{current.Rest, current.Functions} {
				last := [2]haedge.ServiceLoad{prev.Rest, prev.Functions}[i]
				if s.Success < last.Success || s.Failed < last.Failed {
					valid = false
					break
				}
				ok[i] += s.Success - last.Success
				failed[i] += s.Failed - last.Failed
				active[i] += s.Active
			}
		}
	}
	h.previous = slices.Clone(loads)
	h.layout = ScaleBatch{EdgeCount: layout.EdgeCount, Seats: slices.Clone(layout.Seats)}
	h.at = now
	if !valid {
		h.high, h.low = [2]int{}, [2]int{}
		return direction
	}
	// A seat replacement temporarily removes both services. Don't respond to
	// a failure storm by draining another seat, even for the other service.
	for i := range 2 {
		if failed[i] > 0 && float64(failed[i]) >= 0.05*float64(ok[i]+failed[i]) {
			h.reset()
			return direction
		}
	}
	var replicas [2]int
	for _, seat := range layout.Seats {
		replicas[0] += seat.Rest
		replicas[1] += seat.Functions
	}
	growing := false
	for i, target := range []int{p.Rest, p.Functions} {
		if target <= 0 {
			continue
		}
		util := float64(ok[i]) / elapsed.Seconds() / float64(replicas[i]*target)
		switch {
		case util >= 1:
			growing = true
			h.low[i] = 0
			h.high[i]++
			if h.high[i] >= 3 {
				direction[i] = 1
			}
		case util < 0.35 && failed[0]+failed[1] == 0 && active[i] < uint64(replicas[i]):
			h.high[i] = 0
			h.low[i]++
			if h.low[i] >= 12 {
				direction[i] = -1
			}
		default:
			h.low[i], h.high[i] = 0, 0
		}
	}
	if growing {
		for i, d := range direction {
			if d < 0 {
				direction[i] = 0
			}
		}
	}
	return direction
}

// Change one replica on one seat at a time. Reuse the drain planner to check
// both the interim and final N-1 minimum before touching any running process.
func autoTarget(current ScaleBatch, direction [2]int, server contracts.HAServer, live map[string]contracts.HAGateway, services []contracts.HAServicePlan) (ScaleBatch, bool) {
	var best ScaleBatch
	score := -101
	for service, d := range direction {
		if d == 0 {
			continue
		}
		for i, m := range current.Seats {
			member := server.Members[m.Seat[0]-'A']
			n, maxN := m.Rest, member.Replicas["postgrest"]
			if service == 1 {
				n, maxN = m.Functions, member.Replicas["functions"]
			}
			if n+d < 1 || n+d > maxN || -d*n <= score {
				continue
			}
			candidate := ScaleBatch{EdgeCount: current.EdgeCount, Seats: slices.Clone(current.Seats)}
			if service == 0 {
				candidate.Seats[i].Rest += d
			} else {
				candidate.Seats[i].Functions += d
			}
			if _, safe := scaleOrder(live, candidate.Seats, services); !safe {
				continue
			}
			best, score = candidate, -d*n
		}
	}
	return best, score != -101
}

func (s Reservations) autoTick(ctx context.Context, p AutoscalePolicy, h *autoscaleHistory) error {
	if time.Now().Before(h.next) {
		return nil
	}
	server, err := s.Store.HAServer(ctx, p.Server)
	if err != nil || server.ID != p.Server || server.State != "prepared" || server.AllocationID != p.Server {
		return store.ErrHAConflict
	}
	plan, err := s.Store.HAAllocation(ctx, p.Server)
	if err != nil || plan.ID != p.Server || len(plan.Plan.Services) == 0 {
		return store.ErrHAConflict
	}
	rows, err := s.Store.HAGateways(ctx)
	if err != nil {
		return err
	}
	live := map[string]contracts.HAGateway{}
	for _, g := range rows {
		if g.ServerID != p.Server {
			continue
		}
		if g.State != "running" || !g.LocalOnly || len(g.Apps) != 1 || live[g.Seat].ID != "" {
			return store.ErrHAConflict
		}
		// Gateway replacement timestamps survive Manager failover. A
		// manual change also gets a full quiet period before resampling.
		if until := g.UpdatedAt.Add(autoCooldown); time.Now().Before(until) {
			h.reset()
			h.next = until
			return nil
		}
		live[g.Seat] = g
	}
	second := os.Getenv("HA_EDGE_SECOND_DIR")
	current := ScaleBatch{EdgeCount: 1}
	if second != "" {
		current.EdgeCount++
	}
	seats := ""
	for i := range 3 {
		seat := "ABC"[i : i+1]
		g, exists := live[seat]
		if !exists {
			continue
		}
		seats += seat
		a := g.Apps[0]
		current.Seats = append(current.Seats, ScaleMember{Seat: seat, Gateway: g.ID, Rest: a.Rest, Functions: a.Functions})
	}
	if !current.valid() || len(live) != len(seats) || !enoughCapacity(live, "", plan.Plan.Services) {
		return store.ErrHAConflict
	}

	// Keep the same exclusive Edge sessions from observation to actuation.
	// Never adopt a pending batch (including after a Manager restart).
	edge, err := haedge.OpenGroup(ctx, os.Getenv("HA_EDGE_DIR"), second, p.Server, seats)
	if err != nil {
		return ErrRolloutEdge
	}
	defer edge.Close()
	loads, err := edge.Load()
	if err != nil {
		return ErrRolloutEdge
	}
	if pending, err := s.PendingScaleBatch(ctx, p.Server); err != nil || pending != nil {
		return store.ErrHAConflict
	}
	direction := h.observe(time.Now(), p, current, loads)
	target, ok := autoTarget(current, direction, server, live, plan.Plan.Services)
	if !ok {
		return nil
	}
	h.reset()
	err = s.runScaleBatch(ctx, p.Server, target, edge)
	h.next = time.Now().Add(autoCooldown)
	if err == nil {
		slog.Info("HA automatic replica change completed", "server", p.Server, "targets", target.Seats)
	}
	return err
}

// RunAutoscale is started only by the active Manager worker. Recovery of a
// partially drained operation remains explicit via the normal batch API.
func (s Reservations) RunAutoscale(ctx context.Context, p AutoscalePolicy) {
	if p.Rest <= 0 && p.Functions <= 0 {
		return
	}
	var h autoscaleHistory
	ticker := time.NewTicker(autoInterval)
	defer ticker.Stop()
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, cancel := context.WithTimeout(ctx, 10*time.Minute)
			err := s.autoTick(run, p, &h)
			cancel()
			if err != nil {
				h.reset()
				if !failed && ctx.Err() == nil {
					slog.Warn("HA autoscale paused, check edge health and pending scale batches", "server", p.Server)
				}
			}
			failed = err != nil
		}
	}
}
