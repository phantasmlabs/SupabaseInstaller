package dbbackup

import (
	"context"
	"encoding/json"
	"fmt"

	"supabase-manager/internal/contracts"
)

// Recheck the identity and role in the SQL statement that touches a slot.
// The caller has already checked Compose labels, mounts and image ID and
// pinned the running container. No slot identifier is accepted from a CLI.
func slotSQL(ctx context.Context, id string, b contracts.DatabaseBackup, name, statement string) (string, error) {
	if !dockerID.MatchString(id) || !slotName.MatchString(name) || b.Validate(b.DatabaseBackupRequest) != nil {
		return "", ErrSlotUnsafe
	}
	query := fmt.Sprintf(`SET search_path TO pg_catalog;
WITH source AS (
 SELECT cfg.setting::bigint AS cap FROM pg_control_system() ctl, pg_settings cfg
 WHERE cfg.name='max_slot_wal_keep_size' AND cfg.unit='MB'
 AND ctl.system_identifier::text='%s' AND current_setting('server_version_num')='%d'
 AND current_setting('data_directory')='/var/lib/postgresql/data'
 AND NOT pg_is_in_recovery() AND left(pg_walfile_name(pg_current_wal_insert_lsn()),8)='%08X'
), owned AS (
 SELECT slot_name,slot_type,temporary,active,wal_status,restart_lsn,safe_wal_size
 FROM pg_replication_slots WHERE slot_name='%s'
)
`, b.SystemID, b.PostgresVersion, b.Timeline, name) + statement
	out, err := output(ctx, "exec", "--user", "postgres", id, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", query)
	if err != nil || out == "" {
		return "", ErrSlotUnsafe
	}
	return out, nil
}

func (Docker) readSlot(ctx context.Context, id string, b contracts.DatabaseBackup, name string) (slotSnapshot, error) {
	const query = `SELECT json_build_object(
 'LimitMiB',cap, 'Exists',slot_name IS NOT NULL, 'Physical',slot_type='physical',
 'Active',active,'Temporary',temporary,'WALStatus',wal_status,
 'RestartLSN',restart_lsn,'SafeBytes',safe_wal_size)
 FROM source LEFT JOIN owned ON true`
	out, err := slotSQL(ctx, id, b, name, query)
	if err != nil {
		return slotSnapshot{}, err
	}
	var info slotSnapshot
	if json.Unmarshal([]byte(out), &info) != nil {
		return slotSnapshot{}, ErrSlotUnsafe
	}
	return info, nil
}

func (Docker) reserveSlot(ctx context.Context, id string, b contracts.DatabaseBackup, name string) error {
	stmt := fmt.Sprintf(`SELECT (pg_create_physical_replication_slot('%s',true,false)).slot_name
 FROM source WHERE cap>0 AND NOT EXISTS(SELECT FROM owned)`, name)
	out, err := slotSQL(ctx, id, b, name, stmt)
	if err != nil || out != name {
		return ErrSlotUnsafe
	}
	return nil
}

const usableSlot = ` FROM source, owned
 WHERE slot_type='physical' AND NOT temporary AND NOT active`

func (Docker) advanceSlot(ctx context.Context, id string, b contracts.DatabaseBackup, name, target string) error {
	n, err := lsnValue(target)
	if err != nil || n == 0 || n%segmentSize != 0 || formatLSN(n) != target {
		return ErrSlotUnsafe
	}
	stmt := fmt.Sprintf(`SELECT (pg_replication_slot_advance(owned.slot_name,'%[1]s'::pg_lsn)).end_lsn`+usableSlot+`
 AND wal_status IN ('reserved','extended','unreserved')
 AND restart_lsn < '%[1]s'::pg_lsn AND pg_current_wal_flush_lsn() >= '%[1]s'::pg_lsn`, target)
	out, err := slotSQL(ctx, id, b, name, stmt)
	if err != nil || out != target {
		return ErrSlotUnsafe
	}
	return nil
}

func (Docker) dropSlot(ctx context.Context, id string, b contracts.DatabaseBackup, name string) error {
	out, err := slotSQL(ctx, id, b, name, `SELECT 'released',pg_drop_replication_slot(owned.slot_name)`+usableSlot)
	if err != nil || out != "released|" {
		return ErrSlotUnsafe
	}
	return nil
}
