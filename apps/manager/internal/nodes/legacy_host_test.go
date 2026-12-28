package nodes
import("context";"time";"supabase-manager/internal/contracts")
type haHost struct{ host }

func (h haHost) HostResources(context.Context, string) (contracts.HostResources, error) {
	return contracts.HostResources{CollectedAt: time.Now(), CPUCores: 4, CPUPercent: 25, MemoryTotalBytes: 8 << 30, DiskTotalBytes: 120 << 30}, nil
}
