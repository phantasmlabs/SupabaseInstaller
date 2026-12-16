package runtime

import (
	"context"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
	"testing"
)

func TestReconcileCapacityChanges(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeReconcileRunner{}
	backend := NewBackend(root, runner, &sequenceInspector{})
	cfg := baseConfig()
	cfg.Services.Functions = false
	v := contracts.ServiceCapacity{Replicas: 1}
	c := contracts.ProjectCapacity{Gateway: v, Supavisor: v, Operations: 10, Reconnect: 1}
	v.Pool = 5
	c.REST, c.Storage, c.Auth, c.Functions = v, v, v, v
	cfg.Database.Capacity = &c
	var revision int64
	apply := func(want ...string) {
		t.Helper()
		result, err := backend.Reconcile(context.Background(), reconcileRequest(cfg, revision, revision+1))
		if err != nil {
			t.Fatal(err)
		}
		if revision > 0 && !equalStrings(result.RecreatedServices, want) {
			t.Fatalf("revision %d recreated %v, want %v", revision+1, result.RecreatedServices, want)
		}
		revision++
	}
	apply()
	c.REST.Pool++
	apply("rest")
	c.Storage.MemoryMiB = 256
	c.Auth.CPUMillis = 250
	apply("auth", "storage")
	c.REST.Replicas++
	c.Auth.Surge++
	c.Operations++
	c.Functions.Pool++
	apply()
	c.Gateway.MemoryMiB = 64
	apply("api-gw")
	cfg.Database.Capacity = nil
	apply("auth", "rest", "api-gw", "storage")
}
