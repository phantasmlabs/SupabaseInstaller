package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type Store struct {
	db       *sql.DB
	deleting sync.Map
}

type migrationSpec struct {
	name    string
	version int
}

func parseMigrationNames(names []string) ([]migrationSpec, error) {
	migrations := make([]migrationSpec, 0, len(names))
	seen := make(map[int]string, len(names))
	for _, name := range names {
		parts := strings.SplitN(name, "_", 2)
		if len(parts) != 2 || !strings.HasSuffix(name, ".sql") {
			return nil, fmt.Errorf("migration %q has no numeric prefix", name)
		}
		version, err := strconv.Atoi(parts[0])
		if err != nil || version < 1 {
			return nil, fmt.Errorf("migration %q has invalid version", name)
		}
		if previous, exists := seen[version]; exists {
			return nil, fmt.Errorf("duplicate migration version %d in %q and %q", version, previous, name)
		}
		seen[version] = name
		migrations = append(migrations, migrationSpec{name: name, version: version})
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].version < migrations[j].version })
	return migrations, nil
}

func Open(path string) (*Store, error) { return openCatalog(path, false) }

// OpenInspection never creates, adopts or migrates a catalog. Keep a single
// read transaction so all upgrade checks observe the same committed WAL view.
func OpenInspection(path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, os.ErrInvalid
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA query_only=ON; BEGIN"); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// PrepareAuditCarry creates only the additive, version-065 audit tables in
// a private rollback copy. Migration 065 uses IF NOT EXISTS. Do not advance
// schema_migrations or introduce 066 access columns into a 064 catalog.
func PrepareAuditCarry(db *sql.DB) error {
	script, err := migrationFiles.ReadFile("migrations/065_cluster_audit.sql")
	if err != nil || VerifyMigrationHistory(db, 64) != nil {
		return fmt.Errorf("expected original Manager schema")
	}
	_, err = db.Exec(string(script))
	return err
}

// OpenRelocatable requires the caller to authenticate the volume first.
func OpenRelocatable(path string) (*Store, error) { return openCatalog(path, true) }

func openCatalog(path string, relocatable bool) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("database path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	// modernc's txlock=immediate makes every Store.InTx begin with
	// BEGIN IMMEDIATE. Admission therefore serializes its lease, conflict,
	// snapshot and operation writes as one SQLite write transaction.
	dsn := path
	if strings.Contains(dsn, "?") {
		dsn += "&_txlock=immediate"
	} else {
		dsn += "?_txlock=immediate"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	db.SetMaxOpenConns(1)
	var sealed bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='manager_volume_identity')").Scan(&sealed); err != nil || sealed != relocatable {
		_ = db.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("Manager volume mode mismatch")
	}
	var isolated bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='region_recovery_isolation')").Scan(&isolated); err != nil || isolated {
		_ = db.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("isolated region recovery database cannot run Manager workers")
	}
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply %s: %w", pragma, err)
		}
	}
	if err := applyMigrations(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply migrations: %w", err)
	}
	return &Store{db: db}, nil
}

func migrationsList() ([]migrationSpec, error) {
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}
	return parseMigrationNames(names)
}

// VerifyMigrationHistory is for offline release staging only. The migration
// numbers are not contiguous. Check the exact prefix, including historical gaps.
func VerifyMigrationHistory(db *sql.DB, version int) error {
	all, err := migrationsList()
	if err != nil {
		return err
	}
	rows, err := db.Query("SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		return err
	}
	defer rows.Close()
	last := 0
	for _, m := range all {
		if m.version > version {
			break
		}
		if !rows.Next() || rows.Scan(&last) != nil || last != m.version {
			return fmt.Errorf("unexpected migration history at %d", m.version)
		}
	}
	if last != version || rows.Next() {
		return fmt.Errorf("unexpected schema version")
	}
	return rows.Err()
}

func applyMigrations(db *sql.DB) error {
	migrations, err := migrationsList()
	if err != nil {
		return err
	}
	// A downgraded worker must not write a database upgraded by a newer leader.
	var tracked bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='schema_migrations')").Scan(&tracked); err != nil {
		return err
	}
	if tracked {
		var newest int
		if err := db.QueryRow("SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&newest); err != nil {
			return err
		}
		if len(migrations) == 0 || newest > migrations[len(migrations)-1].version {
			return fmt.Errorf("manager database schema is newer than this binary")
		}
	}
	for _, migration := range migrations {
		name, version := migration.name, migration.version
		migrationSQL, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		var applied int
		queryErr := tx.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&applied)
		if queryErr != nil {
			// Migration 001 creates schema_migrations, so it is the only migration
			// that may run before the tracking table exists.
			if version != 1 {
				_ = tx.Rollback()
				return queryErr
			}
			applied = 0
		}
		if applied == 0 {
			if _, err := tx.Exec(string(migrationSQL)); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("migration %s: %w", name, err)
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (?, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))`, version); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("record migration %s: %w", name, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) InTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}
