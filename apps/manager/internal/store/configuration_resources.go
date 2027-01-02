package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// Admission and publication use the same enabled, server-owned port set.
// Older aggregates can mirror a Supavisor listener in Network.PoolerPort.
func configurationPorts(cfg contracts.ProjectConfiguration) map[string]int {
	ports := make(map[string]int, 6)
	add := func(kind string, port int) {
		if port > 0 {
			ports[kind] = port
		}
	}
	add("API", cfg.Network.APIPort)
	if cfg.Services.Studio {
		add("STUDIO", cfg.Network.StudioPort)
	}
	if cfg.Services.DirectDB {
		add("DATABASE", cfg.Network.DirectDatabasePort)
	}
	if cfg.Services.Supavisor {
		add("POOLER_TRANSACTION", cfg.Pooler.TransactionPort)
		add("POOLER_SESSION", cfg.Pooler.SessionPort)
		if port := cfg.Network.PoolerPort; port != cfg.Pooler.TransactionPort && port != cfg.Pooler.SessionPort {
			add("POOLER", port)
		}
	}
	return ports
}

func checkReservedNames(ctx context.Context, tx *sql.Tx, projectID, slug, domain string) error {
	var other string
	err := tx.QueryRowContext(ctx, `SELECT project_id FROM configuration_reservations
 WHERE resource_kind='domain' AND resource_key=? AND project_id<>?
 UNION ALL SELECT id FROM ha_servers WHERE active_id IS NOT NULL
 AND (slug=lower(?) OR (http_host<>'' AND http_host=?)) LIMIT 1`, domain, projectID, slug, strings.TrimRight(strings.ToLower(strings.TrimSpace(domain)), ".")).Scan(&other)
	if err == nil {
		return fmt.Errorf("%w: %s", ErrConfigurationConflict, other)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check reserved server names: %w", err)
	}
	return nil
}

func checkConfigurationResources(ctx context.Context, tx *sql.Tx, projectID, nodeID, domain string, ports map[string]int) error {
	var other string
	if domain != "" {
		if err := checkReservedNames(ctx, tx, projectID, "", domain); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE domain=? AND id<>?`, domain, projectID).Scan(&other)
		if err == nil {
			return fmt.Errorf("%w: %s", ErrConfigurationConflict, other)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check committed domain: %w", err)
		}
	}
	wall := time.Now().UnixNano()
	for _, port := range ports {
		key := strconv.Itoa(port)
		err := tx.QueryRowContext(ctx, `
SELECT project_id FROM port_allocations WHERE node_id=? AND port=? AND project_id<>?
UNION ALL
SELECT project_id FROM configuration_reservations WHERE node_id=? AND resource_kind=? AND resource_key=? AND project_id<>?
UNION ALL
`+haPortOwner+`
LIMIT 1`, nodeID, port, projectID, nodeID, "port:"+key, key, projectID, nodeID, port, wall).Scan(&other)
		if err == nil {
			return fmt.Errorf("%w: %s", ErrConfigurationConflict, other)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check configuration port: %w", err)
		}
	}
	return nil
}

// Publish before deleting the candidate in the same transaction. Otherwise
// a successful dashboard update could expose an in-use port as available.
func publishCanonicalResourcesTx(ctx context.Context, tx *sql.Tx, projectID string, now time.Time) error {
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT config_json FROM project_configuration WHERE project_id=?`, projectID).Scan(&raw); err != nil {
		return fmt.Errorf("read canonical resources: %w", err)
	}
	var cfg contracts.ProjectConfiguration
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return fmt.Errorf("decode canonical resources: %w", err)
	}
	return publishProjectProjectionTx(ctx, tx, projectID, cfg, now)
}

func syncConfigurationResourcesTx(ctx context.Context, tx *sql.Tx, projectID string, cfg contracts.ProjectConfiguration, now time.Time) error {
	d, err := portDeployment(ctx, tx, projectID)
	if err != nil {
		return err
	}
	ports := configurationPorts(cfg)
	if err := checkConfigurationResources(ctx, tx, projectID, d.NodeID, cfg.General.Domain, ports); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET domain=? WHERE id=?`, cfg.General.Domain, projectID); err != nil {
		return err
	}
	// Remove previous bindings together so two services can swap ports.
	// With no explicit API port the runtime reuses the existing allocation.
	if _, err := tx.ExecContext(ctx, `DELETE FROM port_allocations WHERE project_id=? AND node_id=? AND (
		(kind='API' AND ?>0) OR kind IN ('STUDIO','DATABASE','POOLER','POOLER_TRANSACTION','POOLER_SESSION')
	)`, projectID, d.NodeID, cfg.Network.APIPort); err != nil {
		return err
	}
	for kind, port := range ports {
		if _, err := tx.ExecContext(ctx, `INSERT INTO port_allocations(node_id,port,project_id,kind,created_at) VALUES(?,?,?,?,?)`, d.NodeID, port, projectID, kind, formatTime(now)); err != nil {
			return fmt.Errorf("publish %s port: %w", kind, err)
		}
	}
	return nil
}
