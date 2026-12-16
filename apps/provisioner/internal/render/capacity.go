package render

import (
	"fmt"
	"strconv"

	"supabase-manager/internal/contracts"
)

// Only actual container settings participate in recreation. Replica counts,
// rollout overlap and the Functions connection allowance belong to the budget.
type serviceSettings struct {
	cpuMillis, memoryMiB, pool int
	poolKey, planName          string
}

func capacitySettings(c *contracts.ProjectCapacity, name string) serviceSettings {
	if c == nil {
		return serviceSettings{}
	}
	var v contracts.ServiceCapacity
	var settings serviceSettings
	switch name {
	case "rest":
		v = c.REST
		settings.poolKey, settings.planName = "PGRST_DB_POOL", "postgrest"
	case "auth":
		v = c.Auth
		settings.poolKey, settings.planName = "GOTRUE_DB_MAX_POOL_SIZE", "auth"
	case "storage":
		v = c.Storage
		settings.poolKey, settings.planName = "DB_POOL_SIZE", "storage"
	case "functions":
		v = c.Functions
	case "supavisor":
		v = c.Supavisor
	default:
		if !isGateway(name) {
			return serviceSettings{}
		}
		v = c.Gateway
	}
	if settings.poolKey != "" {
		settings.pool = v.Pool
	}
	settings.cpuMillis, settings.memoryMiB = v.CPUMillis, v.MemoryMiB
	return settings
}

// CapacityChanged compares the runtime effect of the optional project limits.
func CapacityChanged(name string, before, after *contracts.ProjectCapacity) bool {
	return capacitySettings(before, name) != capacitySettings(after, name)
}

func applyCapacity(services map[string]any, in Input, cluster bool) error {
	c := in.Configuration.Database.Capacity
	if c == nil {
		return nil
	}
	if len(in.Configuration.CapacityErrorsFor(cluster && in.FunctionsViaPool)) != 0 {
		return fmt.Errorf("database.capacity: invalid service limits or connection budget")
	}
	if pool, ok := in.ClusterPools["functions"]; cluster && ok && in.Configuration.Services.Functions && pool != c.Functions.Pool {
		return fmt.Errorf("database.capacity: functions pool disagrees with HA allocation")
	}
	for name, raw := range services {
		s := capacitySettings(c, name)
		if s == (serviceSettings{}) {
			continue
		}
		service := raw.(map[string]any)
		if s.poolKey != "" {
			if cluster && in.ClusterPools != nil && in.ClusterPools[s.planName] != s.pool {
				return fmt.Errorf("database.capacity: %s pool disagrees with HA allocation", name)
			}
			if service["environment"] == nil {
				service["environment"] = map[string]any{}
			}
			env, ok := service["environment"].(map[string]any)
			if !ok {
				return fmt.Errorf("database.capacity: missing %s environment mapping", name)
			}
			env[s.poolKey] = strconv.Itoa(s.pool)
		}
		if s.cpuMillis > 0 {
			service["cpus"] = float64(s.cpuMillis) / 1000
		}
		if s.memoryMiB > 0 {
			service["mem_limit"] = strconv.Itoa(s.memoryMiB) + "m"
		}
	}
	return nil
}
