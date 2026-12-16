package contracts

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
)

func capacityFixture() ProjectConfiguration {
	return ProjectConfiguration{
		Services: Services{Gateway: true, Database: true, Auth: true, REST: true, Storage: true, Functions: true, Realtime: true, Supavisor: true},
		Database: DatabaseConfig{MaxConnections: 250, Capacity: &ProjectCapacity{
			REST: ServiceCapacity{Replicas: 2, Pool: 10, Surge: 1}, Auth: ServiceCapacity{Replicas: 1, Pool: 8},
			Storage: ServiceCapacity{Replicas: 1, Pool: 6}, Functions: ServiceCapacity{Replicas: 2, Pool: 8, Surge: 1},
			Supavisor: ServiceCapacity{Replicas: 2, Surge: 1}, Gateway: ServiceCapacity{Replicas: 2, Surge: 1},
			Operations: 10, Reconnect: 15, DirectClients: 4, OtherDirect: 3, ExternalClients: 176,
		}},
		Realtime: RealtimeConfig{DatabasePoolSize: 5},
		Pooler:   PoolerConfig{PoolSize: 20, InternalDBPoolSize: 5, MaxClientConnections: 100},
	}
}

func TestProjectCapacityRoutes(t *testing.T) {
	cfg := capacityFixture()
	for _, tc := range []struct {
		viaPool  bool
		expected HAConnections
	}{
		{false, HAConnections{Limit: 250, Steady: 152, Overlap: 63, Operations: 10, Reconnect: 15, Headroom: 10, PoolClients: 176, PoolCapacity: 200}},
		{true, HAConnections{Limit: 250, Steady: 136, Overlap: 55, Operations: 10, Reconnect: 15, Headroom: 34, PoolClients: 200, PoolCapacity: 200}},
	} {
		if got := cfg.ConnectionBudgetFor(tc.viaPool); got != tc.expected {
			t.Fatalf("viaPool=%v got %+v, expected %+v", tc.viaPool, got, tc.expected)
		}
		if err := cfg.CapacityErrorsFor(tc.viaPool); len(err) != 0 {
			t.Fatal(err)
		}
	}
	cfg.Database.Capacity.ExternalClients++
	if len(cfg.CapacityErrors()) != 0 || cfg.CapacityErrorsFor(true)["database.capacity.externalClients"] == "" {
		t.Fatal("function pool overlap must only count against the actual route")
	}
	cfg.Services.Supavisor = false
	cfg.Database.Capacity.ExternalClients = 0
	if cfg.CapacityErrorsFor(true)["database.capacity.externalClients"] == "" {
		t.Fatal("missing Supavisor accepted")
	}
	cfg.Services = Services{Database: true, Gateway: true}
	if got := cfg.ConnectionBudget(); got.Steady != 7 || got.Overlap != 0 || got.PoolCapacity != 0 {
		t.Fatal(got)
	}
}

func TestProjectCapacityBounds(t *testing.T) {
	cfg := capacityFixture()
	c := cfg.Database.Capacity
	c.REST.CPUMillis, c.Auth.MemoryMiB = 9, 5
	c.Storage.Pool, c.Supavisor.Pool = 0, 1
	c.Operations, c.Reconnect = 9, 0
	c.Gateway.Surge, c.Functions.Replicas = 65, math.MaxInt
	c.OtherDirect, c.DirectClients, c.ExternalClients = -1, -1, -1
	errs := cfg.CapacityErrors()
	for _, name := range []string{"rest.cpuMillis", "auth.memoryMiB", "storage.pool", "supavisor.pool", "operations", "reconnect", "gateway.surge", "functions.replicas", "otherDirect", "directClients", "externalClients"} {
		if errs["database.capacity."+name] == "" {
			t.Errorf("missing validation for %s", name)
		}
	}
}

func TestProjectCapacityLegacy(t *testing.T) {
	cfg := capacityFixture()
	cfg.Database.Capacity = nil
	cfg.Pooler.InternalDBPoolSize = 0
	b := cfg.ConnectionBudget()
	if b.Steady != 30 || b.Operations != 10 || b.Headroom != 210 || b.Reconnect != 0 || b.Overlap != 0 {
		t.Fatal(b)
	}
	raw, err := json.Marshal(cfg)
	if err != nil || bytes.Contains(raw, []byte(`"capacity"`)) {
		t.Fatal("legacy shape changed", err)
	}
}
