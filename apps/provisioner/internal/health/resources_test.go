package health

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestHostResourcesReadsCapacityAndUsage(t *testing.T) {
	resources, err := (&DockerSource{}).HostResources(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("HostResources() error = %v", err)
	}
	if resources.CPUCores < 1 || resources.CPUPercent < 0 || resources.CPUPercent > 100 {
		t.Fatalf("unexpected CPU metrics: %#v", resources)
	}
	if _, procAvailable := os.Stat("/proc/meminfo"); procAvailable == nil && resources.MemoryTotalBytes == 0 {
		t.Fatalf("memory metrics are unavailable on a procfs host: %#v", resources)
	}
	if resources.MemoryUsedBytes > resources.MemoryTotalBytes {
		t.Fatalf("unexpected memory metrics: %#v", resources)
	}
	if resources.DiskTotalBytes == 0 || resources.DiskUsedBytes > resources.DiskTotalBytes {
		t.Fatalf("unexpected disk metrics: %#v", resources)
	}
	if resources.CollectedAt.IsZero() || time.Since(resources.CollectedAt) < 0 {
		t.Fatalf("unexpected collection time: %s", resources.CollectedAt)
	}
}

func TestHostResourcesHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&DockerSource{}).HostResources(ctx, t.TempDir()); err == nil {
		t.Fatal("HostResources() succeeded with canceled context")
	}
}

func TestStrictHostResourcesRejectsUnknownCPU(t *testing.T) {
	for _, c := range []struct {
		firstIdle, firstTotal, secondIdle, secondTotal uint64
		valid                                          bool
	}{
		{1, 2, 1, 2, false}, {1, 2, 0, 3, false}, {1, 2, 1, 1, false},
		{1, 2, 3, 3, false}, {1, 2, 2, 3, true}, {1, 2, 1, 3, true},
	} {
		if validCPUInterval(c.firstIdle, c.firstTotal, c.secondIdle, c.secondTotal) != c.valid {
			t.Fatalf("unexpected CPU sample validation: %+v", c)
		}
	}
	result, err := (&DockerSource{}).StrictHostResources(t.Context(), t.TempDir())
	if _, statErr := os.Stat("/proc/stat"); os.IsNotExist(statErr) {
		if err == nil {
			t.Fatal("missing CPU measurement passed strict admission")
		}
	} else if err != nil || result.MemoryTotalBytes == 0 || result.DiskTotalBytes == 0 {
		t.Fatalf("strict host sample: %+v %v", result, err)
	}
}
