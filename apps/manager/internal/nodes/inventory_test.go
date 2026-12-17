package nodes

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type inventoryStub struct {
	nodes     []Observation
	resources contracts.HostResources
	calls     int
}

func (f *inventoryStub) Observations(ctx context.Context) ([]Observation, error) {
	return f.nodes, ctx.Err()
}

func (f *inventoryStub) Resources(ctx context.Context, id string, generation int64) (contracts.HostResources, error) {
	f.calls++
	if id != "node-a" || generation != 7 {
		return contracts.HostResources{}, store.ErrNodeUnavailable
	}
	return f.resources, ctx.Err()
}

func TestInventorySourceUsesServiceFreshnessWithoutProbing(t *testing.T) {
	now := time.Unix(1000, 0)
	f := &inventoryStub{nodes: []Observation{
		{Registration: Registration{ID: "node-a"}, State: "active", Generation: 7, LastSeen: now, Capabilities: []string{"a"}},
		{Registration: Registration{ID: "node-b"}, State: "active", LastSeen: now.Add(-freshness)},
		{Registration: Registration{ID: "node-c"}, State: "pending", ExpiresAt: now},
		{Registration: Registration{ID: "node-d"}, State: "active", LastSeen: now.Add(time.Second)},
	}}
	s := NewWithInventory(nil, nil, 8100, 8199, f)
	s.now = func() time.Time { return now }
	got, err := s.List(t.Context())
	if err != nil || len(got) != 4 || !got[0].Online || got[0].Generation != 7 || got[0].ID != "node-a" ||
		got[1].Online || got[2].State != "expired" || got[3].Online || f.calls != 0 {
		t.Fatalf("unexpected list %v, %v, probes=%d", got, err, f.calls)
	}
	got[0].Capabilities[0] = "changed"
	if f.nodes[0].Capabilities[0] != "a" || f.nodes[2].State != "pending" {
		t.Fatal("source observations mutated")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := s.List(ctx); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled list returned %v, %v", got, err)
	}
}

func TestInventoryResourcesValidation(t *testing.T) {
	f := &inventoryStub{resources: contracts.HostResources{CPUCores: 8, CollectedAt: time.Now()}}
	s := NewWithInventory(nil, nil, 8100, 8199, f)
	ctx := t.Context()
	if _, err := s.Resources(ctx, "local", 7); !errors.Is(err, ErrInvalid) || f.calls != 0 {
		t.Fatalf("local probe reached inventory: %v", err)
	}
	if _, err := s.Resources(ctx, "node-a", 6); !errors.Is(err, store.ErrNodeUnavailable) {
		t.Fatalf("wrong generation: %v", err)
	}
	if got, err := s.Resources(ctx, "node-a", 7); err != nil || got != f.resources {
		t.Fatalf("unexpected resources %v, %v", got, err)
	}
	f.resources.CPUPercent = math.NaN()
	if got, err := s.Resources(ctx, "node-a", 7); !errors.Is(err, store.ErrNodeUnavailable) || got != (contracts.HostResources{}) {
		t.Fatalf("invalid resources accepted %v, %v", got, err)
	}
}
