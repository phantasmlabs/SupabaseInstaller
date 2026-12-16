package render

import (
	"gopkg.in/yaml.v3"
	"strings"
	"supabase-manager/internal/contracts"
	"testing"
)

func capacityInput() Input {
	in := clusterInput()
	cfg := &in.Configuration
	cfg.Database.MaxConnections = 500
	cfg.Realtime.DatabasePoolSize = 5
	v := contracts.ServiceCapacity{Replicas: 2, Surge: 1, CPUMillis: 1250, MemoryMiB: 128}
	c := &contracts.ProjectCapacity{Gateway: v, Supavisor: v, Operations: 10, Reconnect: 1}
	v.Pool = 7
	c.REST, c.Storage, c.Auth, c.Functions = v, v, v, v
	cfg.Database.Capacity = c
	return in
}

func TestCapacityCompose(t *testing.T) {
	in := capacityInput()
	for _, mode := range []string{"cluster", "compact", "upstream"} {
		in.UseUpstreamResources = mode == "upstream"
		if in.UseUpstreamResources {
			in.Configuration.Network.Gateway = contracts.GatewayKong
		}
		var out OutputFiles
		var err error
		if mode == "cluster" {
			out, err = ClusterProject(in, contracts.HAWriterEndpoint{Host: "write.internal.example", Port: 7101})
		} else {
			out, err = Project(in)
		}
		if err != nil {
			t.Fatal(err)
		}
		var doc struct{ Services map[string]map[string]any }
		if err := yaml.Unmarshal([]byte(out.Compose), &doc); err != nil {
			t.Fatal(err)
		}
		count := 0
		for name, s := range doc.Services {
			key := map[string]string{"rest": "PGRST_DB_POOL", "storage": "DB_POOL_SIZE", "auth": "GOTRUE_DB_MAX_POOL_SIZE"}[name]
			if key != "" {
				if got := s["environment"].(map[string]any)[key]; got != "7" {
					t.Errorf("%s %s = %v", name, key, got)
				}
			}
			if key != "" || isGateway(name) || name == "supavisor" || name == "functions" {
				count++
				if s["cpus"] != 1.25 || s["mem_limit"] != "128m" || s["scale"] != nil {
					t.Errorf("invalid limits on %s", name)
				}
			} else if name == "db" && (s["cpus"] != nil || s["mem_limit"] != nil) {
				t.Error("limits leaked to db")
			}
		}
		if count != 6 {
			t.Errorf("limited services = %d", count)
		}
	}
}
func TestCapacityRejectsUnsafeAllocation(t *testing.T) {
	in := capacityInput()
	in.ClusterPools = map[string]int{"postgrest": 8, "auth": 7, "storage": 7, "functions": 7, "supavisor": 20}
	if _, err := ClusterProject(in, contracts.HAWriterEndpoint{Host: "write.internal.example", Port: 7101}); err == nil || !strings.Contains(err.Error(), "disagrees") {
		t.Fatalf("pool mismatch: %v", err)
	}
	in.ClusterPools = nil
	in.Configuration.Database.MaxConnections = 100
	if _, err := Project(in); err == nil || !strings.Contains(err.Error(), "database.capacity") {
		t.Fatalf("budget overflow: %v", err)
	}
}
