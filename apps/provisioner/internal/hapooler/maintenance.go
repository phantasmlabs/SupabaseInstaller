package hapooler

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Endpoint struct {
	Host string
	Port int
}

type Move struct {
	TenantID string // immutable tenant row UUID, not the external ID
	From, To Endpoint
	Replicas []string // all session and transaction pool replicas
}

// Observation must be fresh and include all replicas, including stopped ones.
// Clients counts connections at the traffic boundary. A stopped listener alone
// is not proof that clients disconnected. Ready requires a successful SQL probe.
type Observation struct {
	Name           string
	Clients        int
	Stopped, Ready bool
	Target         Endpoint
}

// Controller is scoped to one cluster, tenant, and exclusive maintenance lease.
// Every mutation must check lease ownership. Isolate durably blocks new clients
// on every ingress (including internal callers) without dropping live sessions.
// Observe must fail if the gate is open or any replica's status is unknown.
// Restore must atomically check the same lease and reopen all routes together.
// Stop and Start affect the entire pinned replica set and must be retryable.
// Eval runs in a separate isolated worker, using the specified endpoint's
// credentials and matching DATABASE_URL. It must wait for the worker to exit.
type Controller interface {
	Isolate(context.Context) error
	Observe(context.Context) ([]Observation, error)
	Stop(context.Context) error
	Start(context.Context, Endpoint) error
	Eval(context.Context, Endpoint, []byte, map[string]string) error
	Restore(context.Context) error
}

var (
	ErrInvalidMove = errors.New("invalid pool maintenance plan")
	ErrPreflight   = errors.New("pool tenant preflight failed")
	ErrIsolation   = errors.New("pool isolation unconfirmed")
	ErrDrain       = errors.New("pool drain unconfirmed")
	ErrStopped     = errors.New("pool disconnection unconfirmed")
	ErrMove        = errors.New("pool tenant move unconfirmed")
	ErrVerify      = errors.New("pool target verification failed")
	ErrReady       = errors.New("pool readiness unconfirmed")
	ErrRestore     = errors.New("pool traffic restoration failed; gate closed")
	tenantPattern  = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
	hostPattern    = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$")
)

func (e Endpoint) valid() bool {
	return hostPattern.MatchString(e.Host) && e.Port > 0 && e.Port <= 65535
}

// Run performs a planned migration. On failure it never unconditionally
// restarts old replicas or reverses a possibly committed database change.
// If the move acknowledgement was lost, check the row at the target using
// Resume instead of bypassing the preflight or replaying the old bootstrap.
func (m Move) Run(ctx context.Context, c Controller) error {
	return m.run(ctx, c, false, 250*time.Millisecond)
}

// Resume reconciles a committed move with its destination before reopening.
// It repeats the full isolation and drain sequence, without mutating the row.
func (m Move) Resume(ctx context.Context, c Controller) error {
	return m.run(ctx, c, true, 250*time.Millisecond)
}

func (m Move) run(ctx context.Context, c Controller, resume bool, interval time.Duration) error {
	if c == nil || !tenantPattern.MatchString(m.TenantID) || m.TenantID == "00000000-0000-0000-0000-000000000000" || !m.From.valid() || !m.To.valid() || m.From == m.To || len(m.Replicas) == 0 {
		return ErrInvalidMove
	}
	names := make(map[string]bool, len(m.Replicas))
	for _, name := range m.Replicas {
		if name == "" || strings.TrimSpace(name) != name || names[name] {
			return ErrInvalidMove
		}
		names[name] = true
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	eval := func(target Endpoint, move bool) bool {
		env := map[string]string{"HA_EXPECT_TENANT_ID": m.TenantID, "POSTGRES_HOST": target.Host, "POSTGRES_PORT": strconv.Itoa(target.Port)}
		script := VerifyScript()
		if move {
			env["HA_POOL_DRAINED"] = "yes"
			env["HA_PREVIOUS_HOST"] = m.From.Host
			env["HA_PREVIOUS_PORT"] = strconv.Itoa(m.From.Port)
			script = MoveScript()
		}
		return ctx.Err() == nil && c.Eval(ctx, target, script, env) == nil
	}
	// Poll only while existing clients finish. Stop and Start must complete
	// before return and are independently checked with fresh observations.
	type requirement int
	const (
		drainedClients requirement = iota
		stoppedReplicas
		readyReplicas
	)
	check := func(phase requirement) bool {
		for ctx.Err() == nil {
			rows, err := c.Observe(ctx)
			if err != nil || len(rows) != len(names) {
				return false
			}
			seen := make(map[string]bool, len(rows))
			drained := true
			for _, r := range rows {
				if !names[r.Name] || seen[r.Name] || r.Clients < 0 || r.Stopped && r.Ready {
					return false
				}
				seen[r.Name] = true
				if r.Clients != 0 {
					drained = false
				}
				if phase == stoppedReplicas && !r.Stopped || phase == readyReplicas && (!r.Ready || r.Target != m.To) {
					return false
				}
			}
			if drained || phase != drainedClients {
				return drained
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(interval):
			}
		}
		return false
	}
	current := m.From
	if resume {
		current = m.To
	}
	if !eval(current, false) {
		return ErrPreflight
	}
	if ctx.Err() != nil || c.Isolate(ctx) != nil {
		return ErrIsolation
	}
	if !check(drainedClients) {
		return ErrDrain
	}
	if ctx.Err() != nil || c.Stop(ctx) != nil || !check(stoppedReplicas) {
		return ErrStopped
	}
	if !resume && !eval(m.To, true) {
		return ErrMove
	}
	if !eval(m.To, false) {
		return ErrVerify
	}
	if !check(stoppedReplicas) {
		return ErrStopped
	}
	if ctx.Err() != nil || c.Start(ctx, m.To) != nil || !check(readyReplicas) {
		return ErrReady
	}
	if !eval(m.To, false) {
		return ErrVerify
	}
	if !check(readyReplicas) || ctx.Err() != nil {
		return ErrReady
	}
	if c.Restore(ctx) != nil {
		// The gate may have opened despite a lost acknowledgement.
		recoverCtx, release := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer release()
		if c.Isolate(recoverCtx) != nil {
			return ErrIsolation
		}
		return ErrRestore
	}
	return nil
}
