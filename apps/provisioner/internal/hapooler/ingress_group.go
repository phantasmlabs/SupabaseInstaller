package hapooler

import "context"

// IngressGroup permanently binds a tenant's independent local TCP listeners
// to one maintenance boundary. The caller must include every member. This is
// process-local and does not imply a fence on other machines.
type IngressGroup struct {
	members []*TCPIngress
}

func NewIngressGroup(members ...*TCPIngress) (*IngressGroup, error) {
	if len(members) < 2 {
		return nil, ErrIngress
	}
	seen := map[*TCPIngress]bool{}
	for _, g := range members {
		if g == nil || seen[g] || g.tenant == "" || g.tenant != members[0].tenant {
			return nil, ErrIngress
		}
		seen[g] = true
		if !g.maintenance.TryLock() {
			return nil, ErrIsolation
		}
		defer g.maintenance.Unlock()
	}
	group := &IngressGroup{members: append([]*TCPIngress(nil), members...)}
	group.lock()
	defer group.unlock()
	for _, g := range members {
		if g.group != nil || g.failed || g.started != members[0].started || g.enabled != members[0].enabled {
			return nil, ErrIngress
		}
	}
	for _, g := range members {
		g.group = group
	}
	return group, nil
}

func (s *IngressGroup) lock() {
	for _, g := range s.members {
		g.mu.Lock()
	}
}
func (s *IngressGroup) unlock() {
	for _, g := range s.members {
		g.mu.Unlock()
	}
}

// Activate opens a new group exactly once after startup checks.
func (s *IngressGroup) Activate() error {
	if len(s.members) < 2 {
		return ErrIngress
	}
	s.lock()
	defer s.unlock()
	for _, g := range s.members {
		if g.group != s || g.failed || g.started {
			return ErrIngress
		}
	}
	for _, g := range s.members {
		g.started = true
		g.enabled = true
	}
	return nil
}

func (s *IngressGroup) Run(ctx context.Context, m Move, b ReplicaRuntime) error {
	return s.apply(ctx, m, b, false)
}
func (s *IngressGroup) Resume(ctx context.Context, m Move, b ReplicaRuntime) error {
	return s.apply(ctx, m, b, true)
}

func (s *IngressGroup) apply(ctx context.Context, m Move, b ReplicaRuntime, resume bool) error {
	if b == nil || len(s.members) == 0 {
		return ErrInvalidMove
	}
	replicas := map[string]bool{}
	for _, g := range s.members {
		if m.TenantID != g.tenant {
			return ErrInvalidMove
		}
		if !g.maintenance.TryLock() {
			return ErrIsolation
		}
		defer g.maintenance.Unlock()
		if g.group != nil && g.group != s {
			return ErrIsolation
		}
		_, clients, err := g.Status()
		if err != nil {
			return ErrIsolation
		}
		for name := range clients {
			replicas[name] = true
		}
	}
	if len(m.Replicas) != len(replicas) {
		return ErrInvalidMove
	}
	for _, name := range m.Replicas {
		if !replicas[name] {
			return ErrInvalidMove
		}
	}
	controller := gatedControl{b, s}
	if resume {
		return m.Resume(ctx, controller)
	}
	return m.Run(ctx, controller)
}

type gatedControl struct {
	ReplicaRuntime
	group *IngressGroup
}

func (c gatedControl) Isolate(ctx context.Context) error {
	return c.WithLease(ctx, func() error {
		c.group.lock()
		defer c.group.unlock()
		if ctx.Err() != nil {
			return ErrIngress
		}
		var err error
		for _, g := range c.group.members {
			g.started, g.enabled = true, false
			if g.failed {
				err = ErrIngress
			}
		}
		return err
	})
}

func (c gatedControl) Observe(ctx context.Context) ([]Observation, error) {
	rows, err := c.ReplicaRuntime.Observe(ctx)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, g := range c.group.members {
		open, n, err := g.Status()
		if err != nil || open {
			return nil, ErrIngress
		}
		for name, v := range n {
			counts[name] += v
		}
	}
	out := make([]Observation, len(rows))
	for i, row := range rows {
		n, ok := counts[row.Name]
		if !ok || row.Clients < 0 {
			return nil, ErrIngress
		}
		row.Clients += n
		out[i] = row
	}
	return out, nil
}

func (c gatedControl) Restore(ctx context.Context) error {
	// Hold admission until the lease provider confirms the callback. If the
	// acknowledgement is lost, no listener may briefly accept a connection.
	locked, opened := false, false
	defer func() {
		if locked {
			c.group.unlock()
		}
	}()
	err := c.WithLease(ctx, func() error {
		c.group.lock()
		locked = true
		if ctx.Err() != nil {
			return ErrIngress
		}
		for _, g := range c.group.members {
			if g.failed || g.enabled {
				return ErrIngress
			}
			for _, n := range g.clients {
				if n != 0 {
					return ErrIngress
				}
			}
		}
		for _, g := range c.group.members {
			g.enabled = true
		}
		opened = true
		return nil
	})
	if !locked {
		return ErrIngress
	}
	if err != nil || !opened || ctx.Err() != nil {
		for _, g := range c.group.members {
			g.enabled = false
		}
		return ErrIngress
	}
	return nil
}
