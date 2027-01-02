package contracts

import "fmt"

// ServiceCapacity is a connection and resource envelope. Replicas and Surge
// describe concurrent instances for admission, not a request to start them.
type ServiceCapacity struct {
	Pool      int `json:"pool"`
	Replicas  int `json:"replicas"`
	Surge     int `json:"surge"`
	CPUMillis int `json:"cpuMillis"`
	MemoryMiB int `json:"memoryMiB"`
}

// ProjectCapacity is opt-in. Persisted projects without this section retain
// their original connection budget and runtime profile.
type ProjectCapacity struct {
	Gateway         ServiceCapacity `json:"gateway"`
	REST            ServiceCapacity `json:"rest"`
	Auth            ServiceCapacity `json:"auth"`
	Storage         ServiceCapacity `json:"storage"`
	Functions       ServiceCapacity `json:"functions"`
	Supavisor       ServiceCapacity `json:"supavisor"`
	Operations      int             `json:"operations"`
	Reconnect       int             `json:"reconnect"`
	OtherDirect     int             `json:"otherDirect"`
	DirectClients   int             `json:"directClients"`
	ExternalClients int             `json:"externalClients"`
}

func (c ProjectCapacity) FieldErrors() map[string]string {
	errs := make(map[string]string)
	check := func(name string, v, minValue, maxValue int) {
		if v < minValue || v > maxValue {
			errs["database.capacity."+name] = fmt.Sprintf("must be between %d and %d", minValue, maxValue)
		}
	}
	check("operations", c.Operations, 10, 100000)
	check("reconnect", c.Reconnect, 1, 100000)
	check("otherDirect", c.OtherDirect, 0, 100000)
	check("directClients", c.DirectClients, 0, 100000)
	check("externalClients", c.ExternalClients, 0, 100000)
	for name, s := range map[string]ServiceCapacity{"gateway": c.Gateway, "rest": c.REST, "auth": c.Auth, "storage": c.Storage, "functions": c.Functions, "supavisor": c.Supavisor} {
		check(name+".replicas", s.Replicas, 1, 64)
		check(name+".surge", s.Surge, 0, 64)
		if s.CPUMillis != 0 {
			check(name+".cpuMillis", s.CPUMillis, 10, 128000)
		}
		if s.MemoryMiB != 0 {
			check(name+".memoryMiB", s.MemoryMiB, 6, 1048576)
		}
		if name == "gateway" || name == "supavisor" {
			if s.Pool != 0 {
				errs["database.capacity."+name+".pool"] = "must be zero"
			}
		} else {
			check(name+".pool", s.Pool, 1, 100000)
		}
	}
	return errs
}

// ConnectionBudget uses the standalone renderer's direct Functions URL.
func (cfg ProjectConfiguration) ConnectionBudget() HAConnections {
	return cfg.ConnectionBudgetFor(false)
}

// ConnectionBudgetFor counts session and transaction backend pools separately
// for explicit capacity plans. Pool clients do not each open another direct
// PostgreSQL connection. A surge consumes resources but provides no guaranteed
// client capacity until promoted to steady state.
func (cfg ProjectConfiguration) ConnectionBudgetFor(functionsViaPool bool) HAConnections {
	c, s, p := cfg.Database.Capacity, cfg.Services, cfg.Pooler
	b := HAConnections{Limit: cfg.Database.MaxConnections, Operations: 10}
	if p.InternalDBPoolSize == 0 {
		p.InternalDBPoolSize = 5
	}
	if s.Realtime {
		b.Steady = cfg.Realtime.DatabasePoolSize
	}
	if c == nil {
		if s.Supavisor {
			b.Steady += p.PoolSize + p.InternalDBPoolSize
			b.PoolCapacity = p.MaxClientConnections
		}
	} else {
		b.Operations, b.Reconnect, b.PoolClients = c.Operations, c.Reconnect, c.ExternalClients
		b.Steady += c.OtherDirect + c.DirectClients
		direct := func(enabled bool, svc ServiceCapacity, pool int) {
			if enabled {
				b.Steady += pool * svc.Replicas
				b.Overlap += pool * svc.Surge
			}
		}
		direct(s.REST, c.REST, c.REST.Pool)
		direct(s.Auth, c.Auth, c.Auth.Pool)
		direct(s.Storage, c.Storage, c.Storage.Pool)
		if s.Functions && functionsViaPool {
			b.PoolClients += c.Functions.Pool * (c.Functions.Replicas + c.Functions.Surge)
		} else {
			direct(s.Functions, c.Functions, c.Functions.Pool)
		}
		if s.Supavisor {
			direct(true, c.Supavisor, 2*p.PoolSize+p.InternalDBPoolSize)
			b.PoolCapacity = p.MaxClientConnections * c.Supavisor.Replicas
		}
	}
	b.Headroom = b.Limit - b.Steady - b.Overlap - b.Operations - b.Reconnect
	return b
}

func (cfg ProjectConfiguration) CapacityErrors() map[string]string {
	return cfg.CapacityErrorsFor(false)
}

func (cfg ProjectConfiguration) CapacityErrorsFor(functionsViaPool bool) map[string]string {
	c := cfg.Database.Capacity
	if c == nil {
		return nil
	}
	errs := c.FieldErrors()
	check := func(name string, v int) {
		if v < 1 || v > 100000 {
			errs[name] = "must be between 1 and 100000"
		}
	}
	check("database.maxConnections", cfg.Database.MaxConnections)
	if cfg.Services.Supavisor {
		check("pooler.poolSize", cfg.Pooler.PoolSize)
		check("pooler.maxClientConnections", cfg.Pooler.MaxClientConnections)
		if cfg.Pooler.InternalDBPoolSize != 0 {
			check("pooler.internalDbPoolSize", cfg.Pooler.InternalDBPoolSize)
		}
	}
	if cfg.Services.Realtime {
		check("realtime.databasePoolSize", cfg.Realtime.DatabasePoolSize)
	}
	// Check all factors before any multiplication of user input.
	if len(errs) != 0 {
		return errs
	}
	b := cfg.ConnectionBudgetFor(functionsViaPool)
	if b.Headroom <= 0 {
		errs["database.maxConnections"] = fmt.Sprintf("must exceed %d connections (%d steady, %d rollout, %d operations, %d reconnect)", b.Limit-b.Headroom, b.Steady, b.Overlap, b.Operations, b.Reconnect)
	}
	if b.PoolClients > b.PoolCapacity {
		errs["database.capacity.externalClients"] = fmt.Sprintf("requires %d pool client slots, only %d available", b.PoolClients, b.PoolCapacity)
	}
	return errs
}

// HAConnections is also the deployed standalone connection budget contract.
type HAConnections struct {
	Limit        int `json:"limit"`
	Steady       int `json:"steady"`
	Overlap      int `json:"overlap"`
	Reconnect    int `json:"reconnect"`
	Operations   int `json:"operations"`
	Headroom     int `json:"headroom"`
	PoolClients  int `json:"poolClients"`
	PoolCapacity int `json:"poolCapacity"`
}
