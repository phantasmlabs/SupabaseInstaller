package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/config"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

// This pair is deliberately narrow. A new release must qualify its own upgrade
// and rollback rules. Never turn an isolated recovery archive into a live DB.
const previousSchema, stagedSchema = 64, 68

var (
	errStaging = errors.New("expected stopped standalone or project-only Manager, matching master key and private new target")
	errCatalog = errors.New("incompatible catalog, incomplete operations or identity conflict")
	errDrift   = errors.New("catalog changed since upgrade, preserve both volumes and reconcile before rollback")
)

// Guard for the first start on a switched volume and later restarts. Do not
// require operations to be idle here: the normal resume workers still own them.
func existingCatalog(cfg config.Config) bool {
	path := cfg.DatabasePath
	info, err := os.Lstat(path)
	if !regularCatalog(path) || err != nil || info.Size() == 0 {
		return false
	}
	db, err := catalog(path, "ro")
	if err != nil {
		return false
	}
	defer db.Close()
	var admin bool
	return store.VerifyMigrationHistory(db, stagedSchema) == nil && db.QueryRow("SELECT EXISTS(SELECT 1 FROM admins WHERE role='admin')").Scan(&admin) == nil && admin && verifyStage(db, cfg)
}

func preservedProjects(db *sql.DB, cfg config.Config) (map[string]bool, error) {
	entries, err := contracts.ParsePreservedProjects(os.Getenv("SBI_PRESERVED_STOPPED"))
	if err != nil || len(entries) > 0 && (cfg.Mode != "standalone" || cfg.BackupSchedule != nil) {
		return nil, errCatalog
	}
	held := make(map[string]bool, len(entries))
	for _, p := range entries {
		var n int
		if db.QueryRow(`SELECT count(*) FROM projects p JOIN project_deployments d ON d.project_id=p.id
            WHERE p.id=? AND p.slug=? AND p.status='STOPPED' AND p.health='STOPPED'
              AND p.config_revision=? AND p.last_good_revision=p.config_revision
              AND d.mode='standalone' AND d.node_id='local' AND d.generation=1`, p.ID, p.Slug, p.Revision).Scan(&n) != nil || n != 1 {
			return nil, errCatalog
		}
		held[p.ID] = true
	}
	return held, nil
}

// Projects without OAuth or MFA might have no encrypted rows yet. Keep
// their key check inside the catalog so control-plane backups carry it too.
// Only immutable historical migration rows are signed. The new rows
// receive independent timestamps on the replay used to authorize rollback.
func stageTag(db *sql.DB, cfg config.Config, owner string) ([]byte, error) {
	var identity string
	if err := db.QueryRow(`SELECT json_array('sbi-manager-stage-v1',?,id,created_at,
	    (SELECT json_group_array(json_array(version,applied_at) ORDER BY version) FROM schema_migrations WHERE version<=?),
	    (SELECT hex(fingerprint) FROM k3s_social_bindings LIMIT 1))
	    FROM admins WHERE id=?`, cfg.Mode, previousSchema, owner).Scan(&identity); err != nil || owner == "" || len(cfg.MasterEncryptionKey) != 32 {
		return nil, errCatalog
	}
	mac := hmac.New(sha256.New, cfg.MasterEncryptionKey)
	mac.Write([]byte(identity))
	// A restart without the exact stop policy must not reactivate a tenant.
	// Retain the existing v1 tag for upgrades that have no preservation set.
	if raw := os.Getenv("SBI_PRESERVED_STOPPED"); raw != "" {
		if _, e := preservedProjects(db, cfg); e != nil {
			return nil, e
		}
		mac.Write([]byte("\x00sbi/preserved-stopped/v1\x00" + raw))
	}
	return mac.Sum(nil), nil
}

func sealStage(db *sql.DB, cfg config.Config) bool {
	var owner string
	if db.QueryRow("SELECT id FROM admins WHERE role='admin' AND (SELECT count(*) FROM admins)=1").Scan(&owner) != nil {
		return false
	}
	tag, err := stageTag(db, cfg, owner)
	if err != nil {
		return false
	}
	if _, err := db.Exec(`CREATE TABLE manager_upgrade_identity(
		singleton INTEGER PRIMARY KEY CHECK(singleton=1), owner TEXT NOT NULL,
		proof BLOB NOT NULL CHECK(length(proof)=32)) STRICT`); err != nil {
		return false
	}
	_, err = db.Exec("INSERT INTO manager_upgrade_identity VALUES(1,?,?)", owner, tag)
	return err == nil && verifyStage(db, cfg)
}

func verifyStage(db *sql.DB, cfg config.Config) bool {
	var owner string
	var tag []byte
	if db.QueryRow(`SELECT owner,proof FROM manager_upgrade_identity WHERE singleton=1
	    AND (SELECT count(*) FROM manager_upgrade_identity)=1`).Scan(&owner, &tag) != nil {
		return false
	}
	expected, err := stageTag(db, cfg, owner)
	return err == nil && hmac.Equal(tag, expected)
}

func stagePresent(db *sql.DB) (bool, error) {
	var found bool
	err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='manager_upgrade_identity')").Scan(&found)
	return found, err
}

type stoppedCatalog struct {
	path       string
	original   os.FileInfo
	lock       *os.File
	db         *sql.DB
	generation int
}

func (s *stoppedCatalog) close() {
	s.db.Close()
	s.lock.Close()
}

func (s *stoppedCatalog) unchanged() bool {
	var generation int
	info, err := os.Lstat(s.path)
	return err == nil && os.SameFile(s.original, info) && s.db.QueryRow("PRAGMA data_version").Scan(&generation) == nil && generation == s.generation
}

func cleanStagePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "?#")
}

func regularCatalog(path string) bool {
	if !cleanStagePath(path) {
		return false
	}
	// Refuse a missing volume and never follow a redirected DB or worker lock.
	for _, suffix := range []string{"", ".worker.lock", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if suffix != "" && os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func stopped(path string, version int) (*stoppedCatalog, error) {
	if !regularCatalog(path) {
		return nil, errStaging
	}
	original, err := os.Lstat(path)
	if err != nil || !original.Mode().IsRegular() {
		return nil, errStaging
	}
	lock, err := acquireWorker(context.Background(), path, false)
	if err != nil {
		return nil, errStaging
	}
	db, err := catalog(path, "ro")
	if err != nil {
		lock.Close()
		return nil, errCatalog
	}
	s := &stoppedCatalog{db: db, lock: lock, original: original, path: path}
	if db.QueryRow("PRAGMA data_version").Scan(&s.generation) != nil || !safeCatalog(db, version) {
		s.close()
		return nil, errCatalog
	}
	return s, nil
}

func safeCatalog(db *sql.DB, version int) bool {
	info, err := inspectCatalog(db)
	if err != nil || info["unfinishedOperations"] != 0 || info["clusters"] != 0 || info["nodes"] != 0 ||
		store.VerifyMigrationHistory(db, version) != nil {
		return false
	}
	var ok bool
	return db.QueryRow(`SELECT EXISTS(SELECT 1 FROM admins)
        AND NOT EXISTS(SELECT 1 FROM ha_servers)
        AND NOT EXISTS(SELECT 1 FROM managed_nodes)
        AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name IN ('manager_volume_identity','region_recovery_isolation'))
        AND NOT EXISTS(SELECT 1 FROM pragma_foreign_key_check)
        AND NOT EXISTS(SELECT 1 FROM operations WHERE status NOT IN ('SUCCEEDED','FAILED','ROLLED_BACK','CANCELLED'))
        AND NOT EXISTS(SELECT 1 FROM project_configuration_leases WHERE julianday(expires_at) IS NULL OR julianday(expires_at)>julianday('now'))
        AND NOT EXISTS(SELECT 1 FROM projects p WHERE p.config_revision<1 OR p.config_revision!=p.last_good_revision
            OR NOT EXISTS(SELECT 1 FROM project_configuration c WHERE c.project_id=p.id
                AND json_type(c.config_json,'$.revision')='integer' AND json_extract(c.config_json,'$.revision')=p.config_revision)
            OR NOT EXISTS(SELECT 1 FROM project_deployments d WHERE d.project_id=p.id
                AND d.mode='standalone' AND d.node_id='local' AND d.generation=1))`).Scan(&ok) == nil && ok
}

// Never provision a new binding to make a staged copy pass. Match the original
// binding and token with the same parser and fingerprint used at startup.
func stageIdentity(s *store.Store, cfg config.Config) bool {
	return catalogIdentity(s, cfg, false)
}

func catalogIdentity(s *store.Store, cfg config.Config, inspectSource bool) bool {
	db := s.DB()
	box, err := secrets.NewCipher(cfg.MasterEncryptionKey)
	if err != nil || checkJointFactors(db, box) != nil {
		return false
	}
	var bindings, projects int
	if db.QueryRow("SELECT (SELECT count(*) FROM k3s_social_bindings),(SELECT count(*) FROM projects)").Scan(&bindings, &projects) != nil {
		return false
	}
	path := os.Getenv("CLUSTER_PROJECT_BINDING_FILE")
	if cfg.Mode == "cluster" {
		if os.Getenv("MANAGER_PROJECT_ONLY") != "1" || bindings != 1 || projects != 0 {
			return false
		}
		service := authadmin.New(s, box, nil, nil)
		if inspectSource && path == "/run/credentials/sbi-standard-manager.service/binding" {
			err = service.VerifyStandardSource(context.Background())
		} else {
			err = service.VerifyK3sProject(context.Background(), path)
		}
		if err != nil {
			return false
		}
	} else if cfg.Mode != "standalone" || bindings != 0 || path != "" || os.Getenv("MANAGER_PROJECT_ONLY") == "1" {
		return false
	}
	rows, err := db.Query(`SELECT project_id,kind,envelope_version,nonce,ciphertext FROM project_secrets
        UNION ALL SELECT project_id,kind,envelope_version,nonce,ciphertext FROM project_secret_versions
        UNION ALL SELECT project_id,provider,envelope_version,nonce,ciphertext FROM social_login
        UNION ALL SELECT project_id,provider,envelope_version,nonce,ciphertext FROM k3s_social_login`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind string
		var env secrets.Envelope
		if rows.Scan(&id, &kind, &env.Version, &env.Nonce, &env.Ciphertext) != nil || id == "" || kind == "" {
			return false
		}
		plain, err := box.Decrypt(id, kind, env)
		clear(plain)
		if err != nil {
			return false
		}
	}
	return rows.Err() == nil
}

// VACUUM INTO takes a consistent SQLite snapshot including committed WAL.
// It never copies a live volume by reading only its main database file.
func stageSnapshot(db *sql.DB, path string) error {
	if _, err := db.Exec("VACUUM INTO ?", path); err != nil || os.Chmod(path, 0600) != nil {
		return errStaging
	}
	return nil
}

// Publish a self-contained file. Never depend on a WAL or SHM inside the
// disposable staging directory. Store.Open enables WAL on the next startup.
func finishStage(db *sql.DB) bool {
	var mode string
	return db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode) == nil && mode == "delete" && db.Close() == nil
}

// stage-upgrade NEW_DIRECTORY, or stage-rollback ORIGINAL_064_DB NEW_DIRECTORY.
// MANAGER_DATABASE_PATH always points to the currently deployed stopped DB.
// Independently retained base64 master key on stdin also covers catalogs that
// do not contain a single encrypted provider yet.
func validUpgradeKey(cfg config.Config, in io.Reader) bool {
	for _, name := range []string{"MANAGER_RELOCATABLE", "MANAGER_VOLUME_ID", "K3S_SOCIAL_BINDING_FILE", "HA_SOCIAL_SERVER_ID"} {
		if os.Getenv(name) != "" {
			return false
		}
	}
	raw, e := io.ReadAll(io.LimitReader(in, 128))
	defer clear(raw)
	expected := make([]byte, base64.StdEncoding.EncodedLen(len(cfg.MasterEncryptionKey)))
	defer clear(expected)
	base64.StdEncoding.Encode(expected, cfg.MasterEncryptionKey)
	return e == nil && len(raw) < 128 && len(cfg.MasterEncryptionKey) == 32 &&
		subtle.ConstantTimeCompare(bytes.TrimSpace(raw), expected) == 1
}

func stageCatalog(cfg config.Config, args []string, in io.Reader) (err error) {
	rollback := len(args) == 3 && (args[0] == "stage-rollback" || args[0] == "stage-rollback-monitor")
	if !rollback && (len(args) != 2 || args[0] != "stage-upgrade") {
		return errStaging
	}
	target := args[len(args)-1]
	if !cleanStagePath(target) || !validUpgradeKey(cfg, in) {
		return errStaging
	}
	oldPath := cfg.DatabasePath
	var live *stoppedCatalog
	if rollback {
		live, err = stopped(cfg.DatabasePath, stagedSchema)
		if err != nil {
			return err
		}
		defer live.close()
		if !verifyStage(live.db, cfg) {
			return errDrift
		}
		oldPath = args[1]
	}
	old, err := stopped(oldPath, previousSchema)
	if err != nil {
		return err
	}
	defer old.close()
	if os.Mkdir(target, 0700) != nil {
		return errStaging
	}
	defer func() {
		if err != nil {
			os.Remove(target)
		}
	}()
	// Only publish manager.db once every check has passed. No overwrite or
	// automatic switch. Consumers must check the exit code and the target.
	temp, e := os.MkdirTemp(target, ".staging-")
	if e != nil {
		return errStaging
	}
	defer os.RemoveAll(temp)
	path := filepath.Join(temp, "candidate")
	if err = stageSnapshot(old.db, path); err != nil {
		return err
	}
	candidate, e := store.Open(path)
	if e != nil {
		return errCatalog
	}
	defer candidate.Close()
	if !safeCatalog(candidate.DB(), stagedSchema) || !stageIdentity(candidate, cfg) || !sealStage(candidate.DB(), cfg) {
		return errCatalog
	}
	if rollback {
		changed := !sameCatalog(candidate.DB(), cfg.DatabasePath)
		if changed && (args[0] != "stage-rollback-monitor" || cfg.Mode != "cluster") {
			return errDrift
		}
		path = filepath.Join(temp, "rollback")
		if err = stageSnapshot(old.db, path); err != nil {
			return err
		}
		clone, e := catalog(path, "rw")
		if e != nil {
			return errStaging
		}
		defer clone.Close()
		if changed && !carryMonitor(clone, cfg, filepath.Join(temp, "replay"), false) {
			return errDrift
		}
		if _, e = clone.Exec("DELETE FROM sessions"); e != nil || !safeCatalog(clone, previousSchema) || !finishStage(clone) {
			return errCatalog
		}
	}
	if !rollback {
		// The upgrade invalidates only management sessions. Supabase Auth sessions live in PostgreSQL.
		if _, e := candidate.DB().Exec("DELETE FROM sessions"); e != nil {
			return errStaging
		}
	}
	if !finishStage(candidate.DB()) || !old.unchanged() || (live != nil && !live.unchanged()) {
		return errDrift
	}
	if os.Link(path, filepath.Join(target, "manager.db")) != nil {
		return errStaging
	}
	return nil
}

// An unattended health poll can legitimately occur before the UI is opened.
// Carry only additive monitoring history, never an admin change or notification
// delivery. Re-migrate the exact proposed rollback copy and demand the same
// full comparison as strict rollback. Both inputs remain untouched.
func carryMonitor(clone *sql.DB, cfg config.Config, replay string, preview bool) bool {
	u := url.URL{Scheme: "file", Path: cfg.DatabasePath, RawQuery: "mode=ro"}
	if store.PrepareAuditCarry(clone) != nil {
		return false
	}
	if _, err := clone.Exec("ATTACH DATABASE ? AS observed", u.String()); err != nil {
		return false
	}
	var ok bool
	if clone.QueryRow(`SELECT NOT EXISTS (SELECT * FROM main.cluster_audit EXCEPT SELECT * FROM observed.cluster_audit)
	AND NOT EXISTS (SELECT 1 FROM observed.cluster_audit a WHERE NOT EXISTS (SELECT 1 FROM main.cluster_audit m WHERE m.id=a.id)
	  AND (a.actor!='monitor' OR a.project!=(SELECT id FROM main.k3s_social_bindings) OR a.finished IS NOT a.started
	    OR a.outcome NOT IN ('alert','cleared') OR a.action NOT IN ('health','health.probe','recovery','recovery.probe',
	        'business.latency','business.queue','business.realtime','business.jobs')))
	AND NOT EXISTS (SELECT 1 FROM observed.cluster_alert_state WHERE notified!=0 OR project!=(SELECT id FROM main.k3s_social_bindings)
	    OR source NOT IN ('health','health.probe','recovery','recovery.probe',
	        'business.latency','business.queue','business.realtime','business.jobs'))
	AND NOT EXISTS (SELECT 1 FROM main.cluster_alert_state m WHERE NOT EXISTS (SELECT 1 FROM observed.cluster_alert_state n
	  WHERE m.project=n.project AND m.source=n.source AND (n.sampled>m.sampled OR (n.sampled=m.sampled AND n.alarms=m.alarms))))
	AND NOT EXISTS (SELECT 1 FROM observed.alert_outbox)`).Scan(&ok) != nil || !ok {
		return false
	}
	if _, err := clone.Exec(`INSERT INTO main.cluster_audit SELECT * FROM observed.cluster_audit a
		WHERE NOT EXISTS (SELECT 1 FROM main.cluster_audit m WHERE m.id=a.id);
		INSERT OR REPLACE INTO main.cluster_alert_state SELECT project,source,sampled,alarms FROM observed.cluster_alert_state;
		DETACH DATABASE observed`); err != nil {
		return false
	}
	if stageSnapshot(clone, replay) != nil {
		return false
	}
	test, err := store.Open(replay)
	if err != nil {
		return false
	}
	defer test.Close()
	return safeCatalog(test.DB(), stagedSchema) && catalogIdentity(test, cfg, preview) && sealStage(test.DB(), cfg) && sameCatalog(test.DB(), cfg.DatabasePath)
}

// Evaluate the real reverse migration on disposable copies *before* stopping
// the service. Never publish a DB from this path. Staging repeats the checks
// under both worker locks after the service has exited.
func previewRollback(cfg config.Config, original string) bool {
	if !existingCatalog(cfg) || !regularCatalog(original) {
		return false
	}
	temp, e := os.MkdirTemp("", "sbi-rollback-check-")
	if e != nil {
		return false
	}
	defer os.RemoveAll(temp)
	for _, entry := range []struct {
		path, name string
		version    int
	}{{original, "old", previousSchema}, {cfg.DatabasePath, "live", stagedSchema}} {
		db, err := catalog(entry.path, "ro")
		if err != nil {
			return false
		}
		ok := safeCatalog(db, entry.version) && stageSnapshot(db, filepath.Join(temp, entry.name)) == nil
		db.Close()
		if !ok {
			return false
		}
	}
	cfg.DatabasePath = filepath.Join(temp, "live")
	clone, e := catalog(filepath.Join(temp, "old"), "rw")
	if e != nil {
		return false
	}
	defer clone.Close()
	replay := filepath.Join(temp, "preview")
	if stageSnapshot(clone, replay) != nil {
		return false
	}
	s, e := store.Open(replay)
	if e != nil {
		return false
	}
	defer s.Close()
	if !safeCatalog(s.DB(), stagedSchema) || !catalogIdentity(s, cfg, true) || !sealStage(s.DB(), cfg) {
		return false
	}
	return sameCatalog(s.DB(), cfg.DatabasePath) || cfg.Mode == "cluster" && carryMonitor(clone, cfg, filepath.Join(temp, "monitor"), true)
}

// Compare a freshly migrated original against the stopped candidate in both
// directions. Only ephemeral Manager sessions and new migration timestamps
// may differ. Any roles, MFA, audit, policy, configuration or other drift is
// a hard stop. Keep both inputs intact even when rollback is refused.
func sameCatalog(db *sql.DB, live string) bool {
	u := url.URL{Scheme: "file", Path: live, RawQuery: "mode=ro"}
	if _, err := db.Exec("ATTACH DATABASE ? AS deployed", u.String()); err != nil {
		return false
	}
	defer db.Exec("DETACH DATABASE deployed")
	rows, err := db.Query("SELECT name FROM main.sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		return false
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			return false
		}
		if name != "sessions" && name != "schema_migrations" {
			tables = append(tables, `"`+strings.ReplaceAll(name, `"`, `""`)+`"`)
		}
	}
	if rows.Err() != nil || rows.Close() != nil {
		return false
	}
	tables = append(tables, "sqlite_schema WHERE name NOT LIKE 'sqlite_%'", "schema_migrations WHERE version<=64")
	for _, table := range tables {
		cols := "*"
		if strings.HasPrefix(table, "sqlite_schema ") {
			cols = "type,name,tbl_name,sql"
		}
		a, b := "SELECT "+cols+" FROM main."+table, "SELECT "+cols+" FROM deployed."+table
		var ok bool
		if db.QueryRow("SELECT (SELECT count(*) FROM ("+a+"))=(SELECT count(*) FROM ("+b+")) AND NOT EXISTS("+a+" EXCEPT "+b+") AND NOT EXISTS("+b+" EXCEPT "+a+")").Scan(&ok) != nil || !ok {
			return false
		}
	}
	return true
}
