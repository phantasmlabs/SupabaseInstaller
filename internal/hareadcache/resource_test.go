package hareadcache

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestP0ResourcePressure(t *testing.T) {
	files := map[string]string{}
	read := func(key string) ([]byte, error) { return []byte(files[key]), nil }
	check := func(want int) {
		t.Helper()
		if v := resourcePressure(read); v != want {
			t.Fatalf("%v: pressure %d want %d", files, v, want)
		}
	}
	check(0)
	files["/proc/pressure/cpu"] = "some avg10=70.12 avg60=0.00 total=3984"
	check(1)
	files["/proc/meminfo"] = "MemTotal: 100000 kB\nMemAvailable: 0 kB\n"
	check(2)
	delete(files, "/proc/meminfo")
	delete(files, "/proc/pressure/cpu")
	files["/sys/fs/cgroup/memory.max"] = "max"
	files["/sys/fs/cgroup/memory.current"] = "2000"
	check(0)
	files["/sys/fs/cgroup/memory.max"] = "2200"
	check(2)
	files["/sys/fs/cgroup/memory.max"] = "2400"
	check(1)
	files["/sys/fs/cgroup/memory.current"] = "2450"
	check(2)
}

func resourceShards() (s CommerceShards) {
	for i := range s {
		c := &Proxy{P0: true, limits: NewLimits(40, 16), orders: newOrderCache(), replicas: &orderReplicas{}}
		c.limits.read.dynamic = &readController{start: 24, floor: 8}
		s[i] = c
	}
	return s
}

func TestP0ResourceSharing(t *testing.T) {
	s := resourceShards()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.StartResourceAllocator(ctx)
	a := allocator{shards: s}
	s[0].local.Add(1000)
	s[1].orders.origin.Add(1000)
	a.sample(0)
	left, right := s[0].ResourceStats(), s[1].ResourceStats()
	for name, total := range map[string]int{"catalog_budget": 48 << 20, "read_ceiling": 56, "order_limit": 512} {
		if left[name].(int)+right[name].(int) != total || (name == "order_limit") != (left[name].(int) < right[name].(int)) {
			t.Fatalf("%s not balanced: %v %v", name, left, right)
		}
	}
	c := s[0]
	c.stock = map[string]int64{"sku": 7}
	c.changed = map[string]int64{"sku": 1}
	body := make([]byte, 64<<10)
	c.pages = map[string]*page{}
	for i := range 290 {
		c.pages[string(rune(i))] = &page{Body: body}
		c.size += len(body)
	}
	a.sample(2)
	if c.size > c.catalogBudget() || c.size == 0 || c.changed["sku"] != 1 || c.stock["sku"] != 7 || c.limits.read.Limit > c.limits.read.max {
		t.Fatal(c.ResourceStats())
	}
	for range 3 {
		a.sample(0)
	}
	if a.level != 2 {
		t.Fatal("pressure dropped prematurely")
	}
	for range 5 {
		a.sample(0)
	}
	if a.level != 0 {
		t.Fatal("no recovery")
	}
}

func TestP0OrderResizeKeepsGrants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := resourceShards()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s.StartResourceAllocator(ctx)
		c := s[0]
		g := c.replicas.admission
		if !g.acquire(t.Context()) || !g.acquire(t.Context()) {
			t.Fatal("missing permit")
		}
		c.applyBudget(10, 1, 4<<20, 2)
		granted := make(chan bool, 1)
		go func() { granted <- g.acquire(t.Context()) }()
		synctest.Wait()
		g.returnOrderPermit()
		synctest.Wait()
		if len(granted) != 0 || g.Active != 1 || g.Waiting != 1 {
			t.Fatal("shrink interrupted a grant")
		}
		c.applyBudget(24, 2, 24<<20, 0)
		select {
		case ok := <-granted:
			if !ok {
				t.Fatal("grant failed")
			}
		case <-time.After(time.Millisecond):
			t.Fatal("growth did not dispatch")
		}
		g.returnOrderPermit()
		g.returnOrderPermit()
	})
}

func TestP0ResourceAllocatorIsOptIn(t *testing.T) {
	s := resourceShards()
	s[1].P0 = false
	s.StartResourceAllocator(t.Context())
	for _, c := range s {
		if c.catalogBudget() != 32<<20 || c.ResourceStats() != nil || c.replicas.admission != nil {
			t.Fatal("changed legacy resources")
		}
	}
}
