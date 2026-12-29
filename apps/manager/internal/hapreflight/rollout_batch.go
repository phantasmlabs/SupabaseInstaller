package hapreflight

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haedge"
	"supabase-manager/internal/nodeidentity"
)

// RolloutBatch binds approval to the reviewed gateway identities, including
// completed seats. Require either upstream isolation or a dedicated managed edge.
type RolloutBatch struct {
	EdgeCount int             `json:"edgeCount,omitempty"`
	Name      string          `json:"name"`
	Target    string          `json:"target"`
	Managed   bool            `json:"managed,omitempty"`
	Isolated  bool            `json:"isolated"`
	Seats     []RolloutMember `json:"seats"`
}
type RolloutMember struct {
	Seat    string `json:"seat"`
	Gateway string `json:"gateway"`
}

func (b RolloutBatch) valid() bool {
	if b.EdgeCount < 0 || b.EdgeCount > 2 || !b.Managed && b.EdgeCount != 0 || b.Managed == b.Isolated || !contracts.ValidHAFunctionName(b.Name) || !nodeidentity.ValidFingerprint(b.Target) || len(b.Seats) < 2 || len(b.Seats) > 3 {
		return false
	}
	seen := map[string]bool{}
	for i, m := range b.Seats {
		if len(m.Seat) != 1 || !strings.Contains("ABC", m.Seat) || i > 0 && b.Seats[i-1].Seat >= m.Seat || len(m.Gateway) != 32 || strings.Trim(m.Gateway, "0123456789abcdef") != "" || seen[m.Gateway] {
			return false
		}
		seen[m.Gateway] = true
	}
	return true
}

type rolloutOps interface {
	VerifyGateway(context.Context, string) (contracts.HAGateway, error)
	DrainRolloutGate(context.Context, string, string, string, string) error
	ResumeRolloutSeat(context.Context, string, string, string, string) error
}

func (s Reservations) RunRolloutBatch(ctx context.Context, id string, b RolloutBatch) error {
	if !b.valid() {
		return ErrFunctionInvalid
	}
	releases, err := s.activeReleases(ctx, id)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(releases, func(r contracts.HAFunctionRelease) bool { return r.Name == b.Name && r.SHA256 == b.Target }) {
		return store.ErrHAConflict
	}
	for _, r := range releases {
		src, e := s.functionSource(ctx, id, r.Name, r.SHA256)
		clear(src)
		if e != nil {
			return e
		}
	}
	read := func() ([]store.RolloutSeat, []contracts.HAGateway, error) {
		current, e := s.activeReleases(ctx, id)
		if e != nil || !sameReleases(current, releases) {
			return nil, nil, store.ErrHAConflict
		}
		rows, e := s.Store.HARolloutSeats(ctx, id)
		if e != nil {
			return nil, nil, e
		}
		gates, e := s.Store.HAGateways(ctx)
		return rows, gates, e
	}
	if !b.Managed {
		return runRolloutBatch(ctx, id, b, s, read)
	}
	a, e := s.Store.HAAllocation(ctx, id)
	if e != nil || a.ID != id {
		return store.ErrHAConflict
	}
	seats := ""
	for _, p := range b.Seats {
		seats += p.Seat
	}
	second := os.Getenv("HA_EDGE_SECOND_DIR")
	// Older clients only reviewed a single edge. Never silently downgrade or
	// expand a reviewed deployment when the operator changes the topology.
	if (second != "") != (b.EdgeCount == 2) {
		return ErrRolloutEdge
	}
	edge, e := haedge.OpenGroup(ctx, os.Getenv("HA_EDGE_DIR"), second, id, seats)
	if e != nil {
		return ErrRolloutEdge
	}
	defer edge.Close()
	// A previous scale request may have left a seat held. Check ownership
	// after acquiring the edge lock, before interpreting or releasing a hold.
	if pending, err := s.PendingScaleBatch(ctx, id); err != nil || pending != nil {
		return store.ErrHAConflict
	}
	return walkRollout(ctx, id, b, s, read, edge, a.Plan.Services)
}

// Re-read the durable per-seat checkpoints after each replacement. An
// interrupted seat takes priority even if it comes last in lexical order.
func runRolloutBatch(ctx context.Context, id string, b RolloutBatch, ops rolloutOps, read func() ([]store.RolloutSeat, []contracts.HAGateway, error)) error {
	return walkRollout(ctx, id, b, ops, read, nil, nil)
}

var ErrRolloutEdge = errors.New("managed upstream not confirmed")
var ErrRolloutCapacity = errors.New("insufficient remaining application replicas")

type rolloutEdge interface {
	Held() string
	Hold(string) error
	Release(string) error
}

func enoughCapacity(live map[string]contracts.HAGateway, skip string, services []contracts.HAServicePlan) bool {
	counts := map[string]int{"gateway": 0, "postgrest": 0, "functions": 0}
	var backend string
	for seat, g := range live {
		if len(g.Apps) != 1 {
			return false
		}
		a := g.Apps[0]
		if a.State != "running" || a.Seat != seat || a.PrimaryID != g.PrimaryID || a.ServerID != g.ServerID || a.Rest < 1 || a.Functions < 1 {
			return false
		}
		// Include services on the drained seat even if no peer runs them.
		for name, n := range map[string]int{"auth": a.Auth, "storage": a.Storage, "supavisor": a.Supavisor} {
			if n < 0 || n > 100 {
				return false
			}
			if n > 0 {
				if name == "storage" {
					if !nodeidentity.ValidFingerprint(a.StorageBackendSHA256) || backend != "" && backend != a.StorageBackendSHA256 {
						return false
					}
					backend = a.StorageBackendSHA256
				}
				if seat == skip {
					n = 0
				}
				counts[name] += n
			}
		}
		if seat == skip {
			continue
		}
		counts["gateway"]++
		counts["postgrest"] += a.Rest
		counts["functions"] += a.Functions
	}
	for _, svc := range services {
		if n, ok := counts[svc.Name]; ok {
			if svc.MinimumReady < 1 || n < svc.MinimumReady {
				return false
			}
			delete(counts, svc.Name)
		}
	}
	return len(counts) == 0
}

func walkRollout(ctx context.Context, id string, b RolloutBatch, ops rolloutOps, read func() ([]store.RolloutSeat, []contracts.HAGateway, error), edge rolloutEdge, services []contracts.HAServicePlan) error {
	if b.Managed != (edge != nil) {
		return ErrRolloutEdge
	}
	pins := slices.Clone(b.Seats)
	replaced := -1
	primary := ""
	for pass := 0; pass <= len(pins); pass++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, gates, err := read()
		if err != nil {
			return err
		}
		if len(rows) != len(pins) {
			return store.ErrHAConflict
		}
		live := map[string]contracts.HAGateway{}
		for _, g := range gates {
			if g.ServerID != id {
				continue
			}
			if primary == "" {
				primary = g.PrimaryID
			}
			if g.PrimaryID == "" || g.PrimaryID != primary || !g.LocalOnly || g.State != "running" || live[g.Seat].ID != "" || g.ID == "" {
				return store.ErrHAConflict
			}
			live[g.Seat] = g
		}
		next, missing := -1, -1
		for i, p := range pins {
			r := rows[i]
			if r.Seat != p.Seat || r.Name != b.Name || r.Target != b.Target {
				return store.ErrHAConflict
			}
			g, ok := live[p.Seat]
			if i == replaced {
				if !ok || r.Step != "verify" || g.ID == p.Gateway {
					return store.ErrHAConflict
				}
				pins[i].Gateway = g.ID
				p = pins[i]
			}
			if !ok {
				if missing >= 0 || r.DrainedID != p.Gateway || (r.Step != "restart-app" && r.Step != "start-app" && r.Step != "restore-gateway") {
					return store.ErrHAConflict
				}
				missing = i
				continue
			}
			if g.ID != p.Gateway || r.DrainedID != "" || (r.Step != "verify" && r.Step != "drain") {
				return store.ErrHAConflict
			}
			if r.Step == "drain" && next < 0 {
				next = i
			}
		}
		expected := len(pins)
		if missing >= 0 {
			next = missing
			expected--
		}
		if len(live) != expected {
			return store.ErrHAConflict
		}
		for _, p := range pins {
			if _, ok := live[p.Seat]; !ok {
				continue
			}
			got, e := ops.VerifyGateway(ctx, p.Gateway)
			if e != nil || got.ID != p.Gateway || got.Seat != p.Seat || got.PrimaryID != primary || got.ServerID != id || !got.LocalOnly || got.State != "running" {
				return ErrGatewayChanged
			}
		}
		if edge != nil {
			held := edge.Held()
			if missing >= 0 && held != pins[missing].Seat {
				return ErrRolloutEdge
			}
			if held != "" && missing < 0 {
				index := slices.IndexFunc(pins, func(m RolloutMember) bool { return m.Seat == held })
				if index < 0 {
					return ErrRolloutEdge
				}
				if rows[index].Step == "verify" {
					if edge.Release(held) != nil {
						return ErrRolloutEdge
					}
				} else {
					next = index
				}
			}
		}
		if next < 0 {
			return nil
		}
		if pass == len(pins) || ctx.Err() != nil {
			return store.ErrHAConflict
		}
		gateway := pins[next].Gateway
		if edge != nil {
			seat := pins[next].Seat
			if missing < 0 && !enoughCapacity(live, seat, services) {
				return ErrRolloutCapacity
			}
			if edge.Hold(seat) != nil {
				return ErrRolloutEdge
			}
			// The drain can take tens of seconds. Recheck every surviving gateway.
			for _, m := range pins {
				if m.Seat == seat {
					continue
				}
				got, e := ops.VerifyGateway(ctx, m.Gateway)
				if e != nil || got.ID != m.Gateway || got.PrimaryID != primary || got.Seat != m.Seat || got.ServerID != id || !got.LocalOnly || got.State != "running" {
					return ErrGatewayChanged
				}
			}
		}
		if missing < 0 {
			if err := ops.DrainRolloutGate(ctx, id, gateway, b.Name, b.Target); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ops.ResumeRolloutSeat(ctx, id, gateway, b.Name, b.Target); err != nil {
			return err
		}
		replaced = next
	}
	return store.ErrHAConflict
}
