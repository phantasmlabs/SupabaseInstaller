package ports

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type Kind string

const (
	KindAPI       Kind = "API"
	KindStudio    Kind = "STUDIO"
	KindDirectDB  Kind = "DATABASE"
	KindPoolerTxn Kind = "POOLER_TRANSACTION"
	KindPoolerSes Kind = "POOLER_SESSION"
)

var ErrExhausted = errors.New("no available port in allocation range")

type Probe interface {
	Available(port int) bool
}

// ContextProbe can inspect resources outside the Manager container. The
// provisioner implementation uses Docker's host-side port bindings, which a
// local net.Listen probe cannot see.
type ContextProbe interface {
	AvailableContext(context.Context, int) (bool, error)
}

// NodeProbe identifies the specific host it checks. A local listener probe
// or the existing single-host provisioner client cannot be used in its place.
type NodeProbe interface {
	ContextProbe
	NodeID() string
}

type NetworkProbe struct{}

func (NetworkProbe) Available(port int) bool {
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

type Allocator struct {
	store  *store.Store
	min    int
	max    int
	nodeID string
	probe  Probe
	host   ContextProbe
	node   NodeProbe
	now    func() time.Time
}

func NewAllocator(store *store.Store, minPort, maxPort int, probe Probe) *Allocator {
	return NewAllocatorWithContextProbe(store, minPort, maxPort, probe, nil)
}

// NewAllocatorWithContextProbe checks native listeners and Docker-published
// ports on the original standalone host only.
func NewAllocatorWithContextProbe(store *store.Store, minPort, maxPort int, probe Probe, host ContextProbe) *Allocator {
	return &Allocator{store: store, min: minPort, max: maxPort, nodeID: contracts.LocalNodeID, probe: probe, host: host, now: time.Now}
}

// NewNodeAllocator is for a single non-local host. The configured node,
// stored deployment and probe identity must agree before any port is used.
// It is deliberately independent of Manager's local network namespace.
func NewNodeAllocator(store *store.Store, minPort, maxPort int, nodeID string, probe NodeProbe) *Allocator {
	return &Allocator{store: store, min: minPort, max: maxPort, nodeID: nodeID, node: probe, now: time.Now}
}

func (a *Allocator) validateTarget(d contracts.ProjectDeployment) error {
	if d.NodeID != a.nodeID || d.Mode != contracts.DeploymentModeStandalone {
		return contracts.ErrDeploymentUnavailable
	}
	if a.nodeID == contracts.LocalNodeID {
		if a.probe == nil {
			return contracts.ErrDeploymentUnavailable
		}
		if host, ok := a.host.(NodeProbe); ok && host.NodeID() != contracts.LocalNodeID {
			return contracts.ErrDeploymentUnavailable
		}
		return d.ValidateLocal()
	}
	if a.node == nil || a.node.NodeID() != d.NodeID {
		return contracts.ErrDeploymentUnavailable
	}
	return nil
}

func (a *Allocator) available(ctx context.Context, port int) (bool, error) {
	if a.node != nil {
		return a.node.AvailableContext(ctx, port)
	}
	if !a.probe.Available(port) {
		return false, nil
	}
	if a.host == nil {
		return true, nil
	}
	return a.host.AvailableContext(ctx, port)
}

// ReserveMany reuses existing service bindings and claims the missing ones
// together. Re-read after a conflict because a competing install may have
// claimed some of the same services, or a candidate may now own a port.
func (a *Allocator) ReserveMany(ctx context.Context, projectID string, kinds []Kind) (map[Kind]int, error) {
	return a.allocate(ctx, projectID, kinds, true)
}

// CandidateMany only selects a hint. Configuration admission binds it to
// the expected deployment and repeats the conflict check transactionally.
func (a *Allocator) CandidateMany(ctx context.Context, projectID string, kinds []Kind) (map[Kind]int, error) {
	return a.allocate(ctx, projectID, kinds, false)
}

func (a *Allocator) allocate(ctx context.Context, projectID string, kinds []Kind, reserve bool) (map[Kind]int, error) {
	var target contracts.ProjectDeployment
	for attempt := 0; ; attempt++ {
		d, existing, err := a.store.ProjectPortReservations(ctx, projectID)
		if err != nil {
			return nil, err
		}
		if err := a.validateTarget(d); err != nil {
			return nil, err
		}
		if attempt > 0 && target != d {
			return nil, contracts.ErrDeploymentUnavailable
		}
		target = d
		allocated := make(map[Kind]int, len(kinds))
		missing := make([]Kind, 0, len(kinds))
		for _, kind := range kinds {
			if _, seen := allocated[kind]; seen {
				continue
			}
			port, ok := existing[string(kind)]
			allocated[kind] = port
			if !ok {
				missing = append(missing, kind)
			}
		}
		if len(missing) == 0 {
			return allocated, nil
		}
		selected := make(map[string]int, len(missing))
		for port := a.min; port <= a.max && len(missing) > 0; port++ {
			inUse, err := a.store.PortInUseOnNode(ctx, d.NodeID, port)
			if err != nil {
				return nil, err
			}
			if inUse {
				continue
			}
			available, err := a.available(ctx, port)
			if err != nil {
				return nil, fmt.Errorf("check host port %d: %w", port, err)
			}
			if !available {
				continue
			}
			kind := missing[0]
			missing = missing[1:]
			allocated[kind] = port
			selected[string(kind)] = port
		}
		if len(missing) > 0 {
			return nil, ErrExhausted
		}
		if !reserve {
			current, err := a.store.GetProjectDeployment(ctx, projectID)
			if err != nil {
				return nil, err
			}
			if current != d {
				return nil, contracts.ErrDeploymentUnavailable
			}
			return allocated, nil
		}
		ok, err := a.store.TryReservePortsForDeployment(ctx, projectID, d, selected, a.now())
		if err != nil {
			return nil, fmt.Errorf("reserve server-owned ports: %w", err)
		}
		if ok {
			return allocated, nil
		}
		if attempt >= a.max-a.min+1 {
			return nil, ErrExhausted
		}
	}
}

func (a *Allocator) ReleaseProject(ctx context.Context, projectID string) error {
	return a.release(ctx, projectID)
}

func (a *Allocator) Release(ctx context.Context, projectID string, kind Kind) error {
	return a.release(ctx, projectID, string(kind))
}

func (a *Allocator) release(ctx context.Context, projectID string, kinds ...string) error {
	d, err := a.store.GetProjectDeployment(ctx, projectID)
	if err != nil {
		return err
	}
	if err := a.validateTarget(d); err != nil {
		return err
	}
	return a.store.ReleasePortsForDeployment(ctx, projectID, d, kinds...)
}
