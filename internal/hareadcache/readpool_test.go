package hareadcache

import (
	"errors"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const labReadGateways = "http://gw0:8080,http://gw1:8080,http://gw2:8080"

func readPoolProxy(t *testing.T, host string) *Proxy {
	t.Helper()
	u := &url.URL{Scheme: "http", Host: host}
	c := New(t.Context(), u, testPolicyFixture(), "test", time.Second, nil)
	c.EnableCommerce(40, 16)
	return c
}

func TestReadPoolScope(t *testing.T) {
	managed := readPoolProxy(t, "managed-gateway-a:8080")
	for _, s := range []string{"", labReadGateways, managed.origin.String() + ",http://managed-gateway-b:8080", "http://other:8080"} {
		if managed.EnableReadPool(s) == nil {
			t.Fatalf("managed seat bypass %q", s)
		}
	}
	if managed.EnableReadPool(managed.origin.String()) != nil || managed.EnableReadPool(managed.origin.String()) == nil {
		t.Fatal("local seat enablement")
	}
	c := readPoolProxy(t, "gw0:8080")
	original := c.pass.Transport
	for _, s := range []string{"http://gw0:8080,http://user@gw1:8080", labReadGateways + "/", labReadGateways + ",http://gw2:8080", "http://gw1:8080", labReadGateways + ",http://other:8080"} {
		if c.EnableReadPool(s) == nil {
			t.Fatalf("invalid targets %q", s)
		}
	}
	if c.EnableReadPool(labReadGateways) != nil || c.pass.Transport != original || c.limits.read.capacity != 640 || c.limits.write.capacity != 0 {
		t.Fatal("pool bypassed original transport or changed write lane")
	}
}

func TestReadPoolFeedback(t *testing.T) {
	c := readPoolProxy(t, "gw0:8080")
	if err := c.EnableReadPool(labReadGateways); err != nil {
		t.Fatal(err)
	}
	g := c.limits.read
	now := time.Now()
	window := func(lat time.Duration, failed int) {
		for i := range 20 {
			g.adjust(now, lat, i < failed)
		}
		now = now.Add(2 * sampleWindow)
		g.adjust(now, lat, false)
	}
	g.Waiting = 100
	window(time.Millisecond, 1)
	if g.Limit != 24 || g.Overloads != 1 {
		t.Fatal(g.LimitStats)
	}
	for range 30 {
		window(time.Millisecond, 0)
	}
	if g.Limit != 40 {
		t.Fatal("demand didn't expand", g.LimitStats)
	}
	window(90*time.Millisecond, 0)
	if g.Limit != 40 {
		t.Fatal("one slow window triggered oscillation")
	}
	window(90*time.Millisecond, 0)
	if g.Limit != 35 {
		t.Fatal("slow response did not reduce limit", g.LimitStats)
	}
	for range 40 {
		window(time.Millisecond, 5)
	}
	if g.Limit != 16 || c.limits.write.Limit != 16 {
		t.Fatal("bad overload floor", g.LimitStats)
	}
	g.Waiting = 0
	for range 20 {
		window(time.Millisecond, 0)
	}
	if g.Limit != 24 {
		t.Fatal("capacity never recovered", g.LimitStats)
	}
}

func TestReadPoolNoReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := readPoolProxy(t, "gw0:8080")
		if err := c.EnableReadPool(labReadGateways); err != nil {
			t.Fatal(err)
		}
		var calls []string
		offline := errors.New("offline")
		c.pool.next = limitOrigin(func(r *http.Request) (*http.Response, error) {
			calls = append(calls, r.URL.Host)
			if r.Host != r.URL.Host || r.URL.RawQuery != "category=eq.2" || r.Header.Get("Authorization") != "Bearer example" {
				t.Fatal("mutated request")
			}
			if len(calls) <= 3 {
				return nil, offline
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})
		req, _ := http.NewRequest("GET", "http://gw0:8080/rest/v1/sbi_products?category=eq.2", nil)
		req.Header.Set("X-SBI-Read-Consistency", "eventual")
		req.Header.Set("Authorization", "Bearer example")
		for i := range 3 {
			_, err := c.transport.RoundTrip(req)
			if err != offline || len(calls) != i+1 || calls[i] != "gw"+string(rune('0'+i))+":8080" {
				t.Fatal("replayed or ignored cooldown", calls)
			}
		}
		res, err := c.transport.RoundTrip(req)
		if err != nil || res.StatusCode != 503 || len(calls) != 3 {
			t.Fatal("no healthy gateways", calls)
		}
		if req.Host != "gw0:8080" || req.URL.Host != req.Host {
			t.Fatal("request mutated")
		}
		time.Sleep(251 * time.Millisecond)
		res, err = c.transport.RoundTrip(req)
		if err != nil || res.StatusCode != 200 || len(calls) != 4 || c.limits.read.Active != 0 {
			t.Fatal("recovery", calls)
		}
		for _, r := range []*http.Request{req.Clone(t.Context()), req.Clone(t.Context())} {
			if len(calls) == 4 {
				r.Method = http.MethodPost
			} else {
				r.Header.Del("X-SBI-Read-Consistency")
			}
			if _, err = c.transport.RoundTrip(r); err != nil || calls[len(calls)-1] != "gw0:8080" {
				t.Fatal("non-eventual read or write moved")
			}
		}
	})
}

func TestReadPoolSingleRecoveryAndGeneration(t *testing.T) {
	p := &ReadPool{gateways: []readGateway{{host: "a"}, {host: "b", latency: 80 * time.Millisecond}}}
	now := time.Now()
	a, old := p.choose(now)
	second, epoch := p.choose(now)
	if a != second {
		t.Fatal("did not prefer faster gateway")
	}
	p.complete(a, epoch, now, 0, false, true, true)
	p.complete(a, old, now, 0, false, false, false)
	if a.until.IsZero() {
		t.Fatal("older success cleared failure")
	}
	now = now.Add(time.Second)
	probe, version := p.choose(now)
	if probe != a {
		t.Fatal("no recovery probe")
	}
	other, v := p.choose(now)
	if other == a {
		t.Fatal("multiple probes")
	}
	p.complete(other, v, now, time.Millisecond, false, false, false)
	p.complete(probe, version, now, time.Millisecond, false, false, false)
	if a.probe || !a.until.IsZero() || a.active != 0 {
		t.Fatal("probe retained capacity")
	}
}

func TestReadPoolConcurrentAccounting(t *testing.T) {
	c := readPoolProxy(t, "gw0:8080")
	if err := c.EnableReadPool(labReadGateways); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	c.pool.next = limitOrigin(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			r, _ := http.NewRequest("GET", "http://gw0:8080/rest/v1/sbi_products", nil)
			r.Header.Set("X-SBI-Read-Consistency", "eventual")
			if _, err := c.transport.RoundTrip(r); err != nil {
				t.Error(err)
			}
			c.pool.Stats()
		})
	}
	wg.Wait()
	if calls.Load() != 100 || c.limits.read.Active != 0 || c.limits.read.Completed != 100 {
		t.Fatal(calls.Load(), c.limits.Stats())
	}
}

func TestP6ReadPoolShedsAndRecovers(t *testing.T) {
	c := readPoolProxy(t, "gw0:8080")
	c.EnableP6()
	if err := c.EnableReadPool(labReadGateways); err != nil {
		t.Fatal(err)
	}
	g := c.limits.read
	now := time.Now()
	window := func(busy bool) {
		for range 20 {
			g.adjust(now, time.Millisecond, busy)
		}
		now = now.Add(2 * sampleWindow)
		g.adjust(now, time.Millisecond, busy)
	}
	window(true)
	if g.Limit != 12 || g.shedding {
		t.Fatal(g.LimitStats)
	}
	window(true)
	if g.Limit != 8 || !g.shedding {
		t.Fatal(g.LimitStats)
	}
	g.Waiting = 16
	g.Active = g.Limit
	if g.acquire(t.Context()) || g.QueueFull != 1 || g.Rejected != 1 {
		t.Fatal("unexpected admission")
	}
	window(false)
	if g.shedding || g.Limit != 8 {
		t.Fatal("single healthy window should reopen the queue, not grow")
	}
	for range 20 {
		window(false)
	}
	if g.Limit != 40 || c.limits.write.Limit != 16 {
		t.Fatal("failed to recover within read budget")
	}
}

func TestP6GuardCooldown(t *testing.T) {
	now := time.Now()
	p := &ReadPool{gateways: []readGateway{
		{until: now.Add(150 * time.Millisecond)}, {until: now.Add(100 * time.Millisecond)},
	}}
	if d := p.cooldown(now); d != 100*time.Millisecond {
		t.Fatal(d)
	}
	p.gateways[1].probe = true
	if d := p.cooldown(now); d != 150*time.Millisecond {
		t.Fatal(d)
	}
	if d := p.cooldown(now.Add(151 * time.Millisecond)); d != 0 {
		t.Fatal(d)
	}
}
