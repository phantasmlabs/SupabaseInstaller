package main

import (
	"database/sql"
	"fmt"

	"supabase-manager/apps/manager/internal/hapreflight"
)

func nativeHAConfig(db *sql.DB, env func(string) string) (bool, hapreflight.AutoscalePolicy, error) {
	enabled, err := nativeHAEnabled(db)
	if err != nil {
		return false, hapreflight.AutoscalePolicy{}, fmt.Errorf("cannot inspect native HA catalog: %w", err)
	}
	if !enabled {
		return false, hapreflight.AutoscalePolicy{}, nil
	}
	policy, err := hapreflight.ReadAutoscalePolicy(env)
	if err != nil {
		return false, hapreflight.AutoscalePolicy{}, fmt.Errorf("invalid HA autoscale configuration: %w", err)
	}
	return true, policy, nil
}

// Existing three-seat projects must remain manageable after an upgrade, even
// between reservation and allocation or on a recovery-only Manager. Neither a
// registered Agent nor a K3s project is evidence of a native HA deployment.
// Only the catalog can select compatibility. Old installation flags may
// survive in a reused environment, including on a new V3 Manager.
func nativeHAEnabled(db *sql.DB) (bool, error) {
	var existing bool
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ha_reservations)
		OR EXISTS(SELECT 1 FROM ha_stages)
		OR EXISTS(SELECT 1 FROM ha_allocations)
		OR EXISTS(SELECT 1 FROM ha_servers)
		OR EXISTS(SELECT 1 FROM ha_recoveries)`).Scan(&existing)
	return existing, err
}
