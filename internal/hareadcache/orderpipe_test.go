package hareadcache

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestP6OrderSessionBudget(t *testing.T) {
	c := &Proxy{orders: newOrderCache(), policy: Policy{Relation: "sbi_products"}}
	c.EnableP6()
	const d = "postgresql://sbi_order_reader@db-b/postgres?sslmode=verify-full&pool_max_conns=100"
	if err := c.EnableOrderReplicas(t.Context(), d+"\n"+strings.Replace(d, "db-b", "db-c", 1)); err != nil {
		t.Fatal(err)
	}
	defer c.CloseOrderReplicas()
	for _, n := range c.replicas.nodes {
		if n.pool.Config().MaxConns != 2 || n.pipe == nil || n.pool.Config().AfterConnect == nil {
			t.Fatal("configuration exceeded session budget")
		}
		n.until.Store(time.Now().Add(time.Minute).UnixNano())
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				if body, err := n.pipe.read(t.Context(), "customer", "claims"); body != nil || err != errOrderCooling {
					t.Errorf("unexpected result %s %v", body, err)
				}
			})
		}
		wg.Wait()
		if n.pipe.flushes.Load() != 0 {
			t.Fatal("sent queued SQL during cooldown")
		}
	}
}

func TestP6OrderPipeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := &orderPipe{ctx: t.Context(), queue: make(chan orderRead)}
	if _, err := p.read(ctx, "", ""); err != context.Canceled {
		t.Fatal(err)
	}
	p.ctx = ctx
	if _, err := p.read(t.Context(), "", ""); err != context.Canceled {
		t.Fatal(err)
	}
}

func TestP6ExpiredOrderNotSent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	n := &orderReplica{pipe: &orderPipe{}}
	n.flush([]orderRead{{ctx: ctx}})
	if n.pipe.expired.Load() != 1 || n.pipe.flushes.Load() != 0 {
		t.Fatal("expired query processed")
	}
}
