package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"supabase-manager/apps/manager/internal/config"
	"supabase-manager/apps/manager/internal/configuration"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type upgradeProject struct {
	UpdatedAt        time.Time               `json:"updatedAt"`
	ID               string                  `json:"id"`
	Slug             string                  `json:"slug"`
	Revision         int64                   `json:"revision"`
	Proof            string                  `json:"proof,omitempty"`
	PreservedCatalog string                  `json:"preservedCatalog,omitempty"`
	Status           contracts.ProjectStatus `json:"status"`
	Health           contracts.HealthStatus  `json:"health"`
	Services         contracts.Services      `json:"services"`
}

type inspection struct {
	Schema   int              `json:"schema"`
	Mode     string           `json:"mode"`
	Core     string           `json:"core"`
	Binding  string           `json:"binding,omitempty"`
	Projects []upgradeProject `json:"projects"`
}

// The standard Manager cannot open the host's escrow directory. systemd
// projects a separate input into the same sandbox as the existing binding.
// This switch never accepts a caller-supplied path or falls back to stdin.
func stagingInput(cfg config.Config) (*os.File, error) {
	const credentials = "/run/credentials/sbi-standard-manager.service"
	switch os.Getenv("SBI_STAGE_CREDENTIAL") {
	case "":
		return os.Stdin, nil
	case "1":
		if cfg.Mode != "cluster" || os.Getenv("MANAGER_PROJECT_ONLY") != "1" ||
			os.Getenv("CREDENTIALS_DIRECTORY") != credentials ||
			os.Getenv("CLUSTER_PROJECT_BINDING_FILE") != credentials+"/binding" {
			return nil, errStaging
		}
		path := credentials + "/upgrade-key"
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 128 {
			return nil, errStaging
		}
		return os.Open(path)
	default:
		return nil, errStaging
	}
}

// Same projection on both sides of the migration. Hash the administrative
// and project records rather than printing secrets or salted password hashes.
// The offline rollback separately compares *all* durable tables and schemas.
func coreDigest(db *sql.DB) (string, error) {
	digest := sha256.New()
	enc := json.NewEncoder(digest)
	for _, q := range []string{
		"SELECT id,username,password_hash,must_change_password,created_at,updated_at FROM admins ORDER BY id",
		"SELECT * FROM recovery_codes ORDER BY id",
		"SELECT * FROM schema_migrations WHERE version<=64 ORDER BY version",
		"SELECT * FROM projects ORDER BY id",
		"SELECT * FROM project_deployments ORDER BY project_id",
		"SELECT * FROM project_configuration ORDER BY project_id",
		"SELECT * FROM project_configs ORDER BY project_id,section,revision",
		"SELECT * FROM project_secrets ORDER BY project_id,kind",
		"SELECT * FROM project_secret_versions ORDER BY project_id,revision,kind",
		"SELECT * FROM social_login ORDER BY project_id,provider",
		"SELECT * FROM k3s_social_bindings ORDER BY id",
		"SELECT * FROM k3s_social_login ORDER BY project_id,provider",
	} {
		rows, e := db.Query(q)
		if e != nil {
			return "", errCatalog
		}
		cols, e := rows.Columns()
		if e != nil || enc.Encode(q) != nil {
			rows.Close()
			return "", errCatalog
		}
		values := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range values {
			dest[i] = &values[i]
		}
		for rows.Next() {
			if rows.Scan(dest...) != nil || enc.Encode(values) != nil {
				rows.Close()
				return "", errCatalog
			}
		}
		if rows.Err() != nil || rows.Close() != nil {
			return "", errCatalog
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// auditEscrowSource checks history before first custody. It emits neither
// a project proof nor an upgrade authorization. The normal inspection must
// still independently recover the original key and verify the live runtime.
func auditEscrowSource(cfg config.Config, archive string) bool {
	if cfg.Mode != "standalone" || !regularCatalog(cfg.DatabasePath) || !regularCatalog(archive) {
		return false
	}
	var previous string
	for i, path := range []string{archive, cfg.DatabasePath} {
		s, err := store.OpenInspection(path)
		if err != nil {
			return false
		}
		defer s.Close()
		db := s.DB()
		staged, err := stagePresent(db)
		var ok bool
		if err != nil || staged || store.VerifyMigrationHistory(db, previousSchema) != nil ||
			db.QueryRow(`SELECT (SELECT max(version) FROM schema_migrations)=64
                AND (SELECT count(*) FROM admins)=1
                AND NOT EXISTS(SELECT 1 FROM pragma_foreign_key_check)
                AND EXISTS(SELECT 1 FROM projects WHERE status='RUNNING')
                AND NOT EXISTS(SELECT 1 FROM projects p WHERE p.status='RUNNING' AND
                    (SELECT count(DISTINCT kind) FROM project_secrets WHERE project_id=p.id
                     AND kind IN ('database-password','jwt-secret','anon-key','service-role-key'))<>4)`).Scan(&ok) != nil || !ok ||
			!catalogIdentity(s, cfg, true) {
			return false
		}
		if i == 0 {
			if db.QueryRow("SELECT count(*)=1 AND min(isolated)=1 FROM region_recovery_isolation").Scan(&ok) != nil || !ok {
				return false
			}
		} else if !safeCatalog(db, previousSchema) {
			return false
		}
		core, err := coreDigest(db)
		if err != nil || core == "" || previous != "" && core != previous {
			return false
		}
		previous = core
	}
	return true
}

func inspectUpgrade(cfg config.Config, key io.Reader, out io.Writer) error {
	if !validUpgradeKey(cfg, key) || !regularCatalog(cfg.DatabasePath) {
		return errStaging
	}
	s, err := store.OpenInspection(cfg.DatabasePath)
	if err != nil {
		return errCatalog
	}
	defer s.Close()
	db := s.DB()
	report := inspection{Mode: cfg.Mode, Projects: []upgradeProject{}}
	var admins int
	if db.QueryRow("SELECT max(version),(SELECT count(*) FROM admins) FROM schema_migrations").Scan(&report.Schema, &admins) != nil ||
		admins != 1 || (report.Schema != previousSchema && report.Schema != stagedSchema) ||
		!safeCatalog(db, report.Schema) || !catalogIdentity(s, cfg, true) {
		return errCatalog
	}
	staged, e := stagePresent(db)
	if e != nil || staged != (report.Schema == stagedSchema) || staged && !existingCatalog(cfg) {
		return errCatalog
	}
	if report.Core, err = coreDigest(db); err != nil {
		return err
	}
	if cfg.Mode == "cluster" {
		if db.QueryRow("SELECT id FROM k3s_social_bindings").Scan(&report.Binding) != nil {
			return errCatalog
		}
	} else {
		box, e := secrets.NewCipher(cfg.MasterEncryptionKey)
		if e != nil {
			return errCatalog
		}
		ctx := context.Background()
		projects, e := s.ListProjects(ctx)
		if e != nil || len(projects) == 0 {
			return errCatalog
		}
		o := configuration.NewOrchestrator(s, nil, box)
		held, e := preservedProjects(db, cfg)
		if e != nil {
			return errCatalog
		}
		running := false
		for _, p := range projects {
			item := upgradeProject{
				ID: p.ID, Slug: p.Slug, Revision: p.ConfigurationRevision,
				Status: p.Status, Health: p.Health, Services: p.Services, UpdatedAt: p.UpdatedAt,
			}
			if held[p.ID] {
				var deployed, desired string
				if o.VerifyPreservedCredentials(ctx, p) != nil || db.QueryRow(`SELECT p.services_json,c.config_json
					FROM projects p JOIN project_configuration c ON c.project_id=p.id WHERE p.id=?`, p.ID).Scan(&deployed, &desired) != nil {
					return errCatalog
				}
				sum := sha256.Sum256([]byte(deployed + "\x00" + desired))
				item.PreservedCatalog = hex.EncodeToString(sum[:])
			} else {
				item.Proof, e = o.InstallerProof(ctx, p)
				if e != nil || item.Proof == "" {
					return errCatalog
				}
				running = running || p.Status == contracts.ProjectStatusRunning
			}
			report.Projects = append(report.Projects, item)
		}
		if len(held) > 0 && !running {
			return errCatalog
		}
	}
	return json.NewEncoder(out).Encode(report)
}

// A staged service acquires the normal worker lock and validates its real
// credentials before this handshake. No API, scheduler, migration, operator
// queue or controller may run while the host is checking the live deployment.
// There is intentionally no network release endpoint or timeout-to-success.
func awaitUpgradeRelease(ctx context.Context, cfg config.Config, pin string) error {
	if !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(pin) {
		return errStaging
	}
	dir := filepath.Dir(cfg.DatabasePath)
	check := func(name string) (bool, error) {
		path := filepath.Join(dir, name)
		info, e := os.Lstat(path)
		if errors.Is(e, os.ErrNotExist) {
			return false, nil
		}
		if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() != 64 {
			return false, errStaging
		}
		b, e := os.ReadFile(path)
		if e != nil || string(b) != pin {
			return false, errStaging
		}
		return true, nil
	}
	if released, err := check("upgrade-" + pin + ".release"); released || err != nil {
		return err
	}
	if waiting, err := check("upgrade-" + pin + ".waiting"); err != nil {
		return err
	} else if !waiting {
		file, e := os.OpenFile(filepath.Join(dir, "upgrade-"+pin+".waiting"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if e != nil {
			return errStaging
		}
		_, e = file.WriteString(pin)
		if file.Close() != nil || e != nil {
			return errStaging
		}
	}
	for {
		if released, err := check("upgrade-" + pin + ".release"); released || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
