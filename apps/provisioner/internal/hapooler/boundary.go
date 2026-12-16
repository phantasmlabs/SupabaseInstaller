package hapooler

import (
	"context"
	"strconv"
	"time"
)

// Fence closes all listeners before waiting for both the proxy and pool
// sockets. It never drops a live client or restarts an unconfirmed replica.
func (g *TCPIngress) Fence(ctx context.Context, b ReplicaRuntime, stop bool) error {
	if b == nil || !g.maintenance.TryLock() {
		return ErrIsolation
	}
	defer g.maintenance.Unlock()
	if g.group != nil {
		return ErrIsolation
	}
	c := gatedControl{b, &IngressGroup{members: []*TCPIngress{g}}}
	if err := c.Isolate(ctx); err != nil {
		return ErrIsolation
	}
	for {
		rows, err := c.Observe(ctx)
		if err != nil || !g.complete(rows) {
			return ErrDrain
		}
		drained := true
		for _, r := range rows {
			if r.Clients != 0 {
				drained = false
			}
		}
		if drained {
			break
		}
		select {
		case <-ctx.Done():
			return ErrDrain
		case <-time.After(250 * time.Millisecond):
		}
	}
	if !stop {
		return nil
	}
	if c.Stop(ctx) != nil {
		return ErrStopped
	}
	rows, err := c.Observe(ctx)
	if err != nil || !g.complete(rows) {
		return ErrStopped
	}
	for _, r := range rows {
		if !r.Stopped || r.Clients != 0 {
			return ErrStopped
		}
	}
	return nil
}

func (g *TCPIngress) complete(rows []Observation) bool {
	_, counts, err := g.Status()
	if err != nil || len(rows) != len(counts) {
		return false
	}
	for _, r := range rows {
		if _, ok := counts[r.Name]; !ok || r.Clients < 0 || r.Ready && r.Stopped {
			return false
		}
		delete(counts, r.Name)
	}
	return len(counts) == 0
}

// RestoreVerified admits clients only after fresh tenant and SQL checks.
// This is also the explicit startup action after a process restart.
func (g *TCPIngress) RestoreVerified(ctx context.Context, b ReplicaRuntime, target Endpoint) error {
	if b == nil || !target.valid() || !g.maintenance.TryLock() {
		return ErrIsolation
	}
	defer g.maintenance.Unlock()
	if g.group != nil {
		return ErrIsolation
	}
	c := gatedControl{b, &IngressGroup{members: []*TCPIngress{g}}}
	if open, _, err := g.Status(); err != nil || open {
		return ErrIsolation
	}
	env := map[string]string{"POSTGRES_HOST": target.Host, "POSTGRES_PORT": strconv.Itoa(target.Port), "HA_EXPECT_TENANT_ID": g.tenant}
	if c.Eval(ctx, target, VerifyScript(), env) != nil {
		return ErrVerify
	}
	rows, err := c.Observe(ctx)
	if err != nil || !g.complete(rows) {
		return ErrReady
	}
	for _, r := range rows {
		if r.Stopped || !r.Ready || r.Clients != 0 || r.Target != target {
			return ErrReady
		}
	}
	if c.Restore(ctx) != nil {
		return ErrRestore
	}
	return nil
}
