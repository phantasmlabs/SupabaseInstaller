package hareadcache

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"
)

// Each process shares a catalog budget and order read permits across its two
// shards. Physical DB pool sizes and per-shard hard backlog bounds stay fixed.
// Shrinking a budget never revokes an existing grant or closes a connection.
type shardResources struct {
	catalogBytes      int // Proxy.mu
	ceiling, pressure int // read lane mutex
}

func (c *Proxy) catalogBudget() int {
	if c.limits != nil && c.limits.resources != nil {
		return c.limits.resources.catalogBytes
	}
	return 32 << 20
}

func (c *Proxy) ResourceStats() map[string]any {
	if c.limits == nil || c.limits.resources == nil {
		return nil
	}
	c.mu.Lock()
	out := map[string]any{"catalog_bytes": c.size, "catalog_budget": c.catalogBudget()}
	c.mu.Unlock()
	g := c.limits.read
	g.mu.Lock()
	out["pressure_level"], out["read_ceiling"] = c.limits.resources.pressure, g.max
	g.mu.Unlock()
	g = c.replicas.admission
	g.mu.Lock()
	out["order_limit"], out["order_active"], out["order_waiting"] = g.Limit, g.Active, g.Waiting
	g.mu.Unlock()
	return out
}

func (g *lane) returnOrderPermit() {
	g.mu.Lock()
	g.Active--
	g.dispatch()
	g.mu.Unlock()
}

// Configure before accepting traffic. Missing PSI/cgroup files are normal
// outside Linux. In that case demand sharing and the existing latency-based
// limiter still operate.
func (s CommerceShards) StartResourceAllocator(ctx context.Context) {
	for _, c := range s {
		if c == nil || !c.P0 || c.limits == nil || c.limits.read == nil || c.limits.read.dynamic == nil || c.replicas == nil || c.orders == nil || c.limits.resources != nil {
			return
		}
	}
	for _, c := range s {
		c.limits.resources = &shardResources{ceiling: c.limits.read.max, catalogBytes: 24 << 20}
		c.replicas.admission = &lane{LimitStats: LimitStats{Limit: 256}, capacity: 640}
	}
	a := allocator{shards: s}
	a.sample(resourcePressure(os.ReadFile))
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.sample(resourcePressure(os.ReadFile))
			}
		}
	}()
}

type allocator struct {
	shards         CommerceShards
	level, healthy int
	last, rate     [2][2]uint64 // catalog requests, order misses for each shard
}

func (a *allocator) sample(level int) {
	if level >= a.level {
		a.level, a.healthy = level, 0
	} else {
		a.healthy++
		if a.healthy >= 4 {
			a.level--
			a.healthy = 0
		}
	}
	for i, c := range a.shards {
		demand := [2]uint64{c.local.Load() + c.shared.Load() + c.miss.Load(), c.orders.origin.Load()}
		for k, n := range demand {
			a.rate[i][k] = (a.rate[i][k] + (n - a.last[i][k])) / 2
		}
		a.last[i] = demand
	}
	reads := [3]int{56, 40, 24}[a.level]
	orders := [3]int{512, 320, 160}[a.level]
	mib := [3]int{48, 32, 12}[a.level]
	for i, c := range a.shards {
		share := func(resource, total, lo, hi int) int {
			// Half the permits are guaranteed; the rest follow relative demand.
			left, right := a.rate[0][resource]+1, a.rate[1][resource]+1
			first := total/4 + int(uint64(total/2)*left/(left+right))
			first = max(lo, total-hi, min(hi, total-lo, first))
			if i == 0 {
				return first
			}
			return total - first
		}
		c.applyBudget(share(0, reads, 8, 40), share(1, orders, 32, 384), share(0, mib, 4, 32)<<20, a.level)
	}
}

func (c *Proxy) applyBudget(read, orders, memory, pressure int) {
	budget := c.limits.resources
	g := c.limits.read
	g.mu.Lock()
	budget.pressure = pressure
	g.max = min(budget.ceiling, read)
	g.dynamic.start = min(24, g.max)
	g.dynamic.floor = min(g.dynamic.start, 8)
	g.Limit = min(g.Limit, g.max)
	g.dispatch()
	g.mu.Unlock()
	g = c.replicas.admission
	g.mu.Lock()
	g.Limit = orders
	g.dispatch()
	g.mu.Unlock()
	// Only trim page bodies. Never erase stock or invalidation watermarks.
	c.mu.Lock()
	budget.catalogBytes = memory
	if c.size > memory {
		for key, p := range c.pages {
			delete(c.pages, key)
			c.size -= len(p.Body)
			if c.size <= memory {
				break
			}
		}
	}
	c.mu.Unlock()
}

// Return 0 for normal headroom, 1 for CPU contention or low memory,
// and 2 for critical memory pressure. Check the VM and container separately.
func resourcePressure(read func(string) ([]byte, error)) int {
	file := func(path string) string { b, _ := read(path); return strings.TrimSpace(string(b)) }
	number := func(s string) uint64 {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0
		}
		return v
	}
	level := 0
	memory := func(free, total uint64) {
		if total == 0 {
			return
		}
		if free < total/10 {
			level = 2
		} else if free < total/5 {
			level = max(level, 1)
		}
	}
	var free, total uint64
	var found bool
	for line := range strings.SplitSeq(file("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = number(f[1])
		case "MemAvailable:":
			free = number(f[1])
			found = free > 0 || f[1] == "0"
		}
	}
	if found {
		memory(free, total)
	}
	if limit := number(file("/sys/fs/cgroup/memory.max")); limit > 0 {
		if used := number(file("/sys/fs/cgroup/memory.current")); used > 0 {
			memory(limit-min(limit, used), limit)
		}
	}
	for _, path := range []string{"/proc/pressure/cpu", "/sys/fs/cgroup/cpu.pressure"} {
		f := strings.Fields(file(path))
		if len(f) > 1 && f[0] == "some" && strings.HasPrefix(f[1], "avg10=") {
			if v, err := strconv.ParseFloat(f[1][6:], 64); err == nil && v >= 70 {
				level = max(level, 1)
			}
		}
	}
	return level
}
