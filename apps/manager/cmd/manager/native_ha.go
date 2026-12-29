package main

import (
	"database/sql"
	"fmt"

	"supabase-manager/apps/manager/internal/hapreflight"
)

func nativeHAConfig(db *sql.DB, env func(string) string) (bool, hapreflight.AutoscalePolicy, error) {
	enabled, err := nativeHAEnabled(db, env)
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
func nativeHAEnabled(db *sql.DB, env func(string) string) (bool, error) {
	if env("SBI_NATIVE_HA") == "1" || env("HA_AUTO_PREPARE_TRUST") == "1" ||
		env("HA_SOCIAL_SERVER_ID") != "" || env("HA_AUTOSCALE_SERVER") != "" ||
		(env("HA_APP_SERVICES") != "" && env("HA_APP_SERVICES") != "off") {
		return true, nil
	}
	var existing bool
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ha_reservations)
		OR EXISTS(SELECT 1 FROM ha_stages)
		OR EXISTS(SELECT 1 FROM ha_allocations)
		OR EXISTS(SELECT 1 FROM ha_servers)
		OR EXISTS(SELECT 1 FROM ha_recoveries)`).Scan(&existing)
	return existing, err
}
