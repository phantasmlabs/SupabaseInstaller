package hapreflight

import (
	"testing"

	"supabase-manager/internal/contracts"
)

func TestSeatCapacityFollowsServicePaths(t *testing.T) {
	s, _, p := fixture()
	p.Budget.MaxConnections = 1000
	for i := range p.Services {
		switch p.Services[i].Name {
		case "functions":
			p.Services[i].Replicas = [3]int{2, 1, 3}
		case "postgrest":
			p.Services[i].Replicas = [3]int{1, 2, 1}
		}
	}
	r := check(t, s, p)
	if len(r.CapacityBySeat) != 3 {
		t.Fatal("missing seats")
	}
	sum := p.Budget.Realtime + p.Budget.OtherDirect + p.Budget.DirectClients
	for i, v := range r.CapacityBySeat {
		if v.Seat != string(rune('A'+i)) || v.NodeID != p.Members[i].NodeID || !v.Usable || v.Replicas != []int{7, 7, 8}[i] || v.Backend != []int{49, 59, 49}[i] || v.PoolClients != []int{16, 8, 24}[i] || v.PoolCapacity != 100 || v.Resources == nil || *v.Resources != (contracts.HASeatSpare{}) {
			t.Fatal(v)
		}
		sum += v.Backend
	}
	if sum != r.Connections.Steady {
		t.Fatal("seat totals double-count surge")
	}
}

func TestSeatSpareUsesSignedUnits(t *testing.T) {
	s, a, p := fixture()
	a.bad = "resources"
	r := check(t, s, p, "cpu", "memory", "disk")
	v := r.CapacityBySeat[2]
	if v.Usable || v.PoolCapacity != 0 || v.Backend != 49 || v.Resources == nil || v.Resources.CPUMilliSpare != -4 || v.Resources.MemoryMiBSpare != -1 || v.Resources.DiskGiBSpare != -1 {
		t.Fatalf("%+v %+v", v, v.Resources)
	}
	a.bad = "stale"
	if check(t, s, p, "resources_unknown").CapacityBySeat[2].Resources != nil {
		t.Fatal("stale measurements shown as current")
	}
}
