package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// portDeployment checks both the authoritative mapping and outstanding
// claims. Changing a mapping alone must never move or free reservations
// from a previous node, or publish a candidate from an older generation.
func portDeployment(ctx context.Context, db rowQuerier, projectID string) (contracts.ProjectDeployment, error) {
	var d contracts.ProjectDeployment
	if _, bound := boundTarget(ctx); bound {
		target, err := resolveTarget(ctx, db, projectID, "")
		if err != nil {
			return contracts.ProjectDeployment{}, err
		}
		d = target.Deployment
	} else {
		var err error
		d, err = getProjectDeployment(ctx, db, projectID)
		if err != nil {
			return contracts.ProjectDeployment{}, err
		}
	}
	var stale bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM port_allocations WHERE project_id=? AND node_id<>?
		UNION ALL
		SELECT 1 FROM configuration_reservations WHERE project_id=? AND (node_id<>? OR generation<>?)
	)`, projectID, d.NodeID, projectID, d.NodeID, d.Generation).Scan(&stale)
	if err != nil {
		return contracts.ProjectDeployment{}, fmt.Errorf("check port ownership: %w", err)
	}
	if stale {
		return contracts.ProjectDeployment{}, contracts.ErrDeploymentUnavailable
	}
	return d, nil
}

// ProjectPortReservations returns committed claims for candidate selection.
// The deployment must be checked again when committing the selected ports.
func (s *Store) ProjectPortReservations(ctx context.Context, projectID string) (contracts.ProjectDeployment, map[string]int, error) {
	d, err := portDeployment(ctx, s.db, projectID)
	if err != nil {
		return contracts.ProjectDeployment{}, nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT kind, port FROM port_allocations WHERE project_id=? AND node_id=?`, projectID, d.NodeID)
	if err != nil {
		return contracts.ProjectDeployment{}, nil, fmt.Errorf("read port reservations: %w", err)
	}
	defer rows.Close()
	ports := make(map[string]int)
	for rows.Next() {
		var kind string
		var port int
		if err := rows.Scan(&kind, &port); err != nil {
			return contracts.ProjectDeployment{}, nil, err
		}
		ports[kind] = port
	}
	return d, ports, rows.Err()
}

func (s *Store) ReservedPort(ctx context.Context, projectID, kind string) (int, error) {
	_, ports, err := s.ProjectPortReservations(ctx, projectID)
	if err != nil {
		return 0, err
	}
	port, ok := ports[kind]
	if !ok {
		return 0, ErrNotFound
	}
	return port, nil
}

// PortInUse is the legacy single-host lookup.
func (s *Store) PortInUse(ctx context.Context, port int) (bool, error) {
	return s.PortInUseOnNode(ctx, contracts.LocalNodeID, port)
}

// PortInUseOnNode includes committed allocations, pending candidates and
// active HA claims. Only this read-only probe can skip the caller's own
// claim, and only if both its identity and its ownership type still match.
// Admission or reservation must repeat the check in a write transaction.
func (s *Store) PortInUseOnNode(ctx context.Context, nodeID string, port int) (bool, error) {
	ignored, _ := ctx.Value(haClaimKey{}).(haClaim)
	return portInUse(ctx, s.db, nodeID, port, ignored, time.Now())
}

const haPortOwner = `SELECT 'HA reservation' FROM ha_reserved_ports p JOIN ha_claims h ON h.id=p.reservation_id
	WHERE p.node_id=? AND p.port=? AND (h.allocated OR h.expires_at_ns>?) AND NOT (h.id=? AND h.allocated=?)`

func portInUse(ctx context.Context, db rowQuerier, nodeID string, port int, ignoredHA haClaim, now time.Time) (bool, error) {
	if strings.TrimSpace(nodeID) == "" {
		return false, contracts.ErrDeploymentUnavailable
	}
	key := strconv.Itoa(port)
	var used bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM port_allocations WHERE node_id=? AND port=?
		UNION ALL
		SELECT 1 FROM configuration_reservations WHERE node_id=? AND resource_kind=? AND resource_key=?
		UNION ALL `+haPortOwner+`
	)`, nodeID, port, nodeID, "port:"+key, key, nodeID, port, now.UnixNano(), ignoredHA.id, ignoredHA.allocated).Scan(&used)
	if err != nil {
		return false, fmt.Errorf("check port candidate: %w", err)
	}
	return used, nil
}

func (s *Store) TryReservePorts(ctx context.Context, projectID string, reservations map[string]int, now time.Time) (bool, error) {
	return s.TryReservePortsForDeployment(ctx, projectID, contracts.LocalDeployment(), reservations, now)
}

// TryReservePortsForDeployment atomically claims a set of ports only if the
// probe's target is still current. Any conflict rolls back the whole set.
func (s *Store) TryReservePortsForDeployment(ctx context.Context, projectID string, expected contracts.ProjectDeployment, reservations map[string]int, now time.Time) (bool, error) {
	conflict := errors.New("port reservation conflict")
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		d, err := portDeployment(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if d != expected {
			return contracts.ErrDeploymentUnavailable
		}
		// Caller-provided timestamps are for project records. Never let a
		// simulated or future project clock expire a live planning lease.
		wall := time.Now()
		for kind, port := range reservations {
			used, err := portInUse(ctx, tx, d.NodeID, port, haClaim{}, wall)
			if err != nil {
				return err
			}
			if used {
				return conflict
			}
			result, err := tx.ExecContext(ctx, `
INSERT INTO port_allocations(node_id, port, project_id, kind, created_at)
VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, d.NodeID, port, projectID, kind, formatTime(now))
			if err != nil {
				return fmt.Errorf("reserve %s port: %w", kind, err)
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count != 1 {
				return conflict
			}
		}
		return nil
	})
	if errors.Is(err, conflict) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) ReleaseProjectPorts(ctx context.Context, projectID string) error {
	return s.ReleasePortsForDeployment(ctx, projectID, contracts.LocalDeployment())
}

func (s *Store) ReleasePort(ctx context.Context, projectID, kind string) error {
	return s.ReleasePortsForDeployment(ctx, projectID, contracts.LocalDeployment(), kind)
}

// ReleasePortsForDeployment releases the supplied service kinds, or all
// project allocations if no kinds were supplied. It never frees candidates.
func (s *Store) ReleasePortsForDeployment(ctx context.Context, projectID string, expected contracts.ProjectDeployment, kinds ...string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		d, err := portDeployment(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if d != expected {
			return contracts.ErrDeploymentUnavailable
		}
		if len(kinds) == 0 {
			_, err := tx.ExecContext(ctx, `DELETE FROM port_allocations WHERE project_id=? AND node_id=?`, projectID, d.NodeID)
			return err
		}
		for _, kind := range kinds {
			if _, err := tx.ExecContext(ctx, `DELETE FROM port_allocations WHERE project_id=? AND node_id=? AND kind=?`, projectID, d.NodeID, kind); err != nil {
				return fmt.Errorf("release %s port: %w", kind, err)
			}
		}
		return nil
	})
}
