package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

var ErrNotFound = errors.New("not found")

func (s *Store) CreateProject(ctx context.Context, project contracts.Project, configuration contracts.ProjectConfiguration) error {
	configuration.Revision = 1
	if configurationHasReplacement(configuration) {
		return errors.New("secret cipher is required for replacement values")
	}
	return s.CreateProjectWithSecrets(ctx, project, configuration, nil)
}

func configurationHasReplacement(cfg contracts.ProjectConfiguration) bool {
	if c := cfg.Auth.Captcha; c != nil && (c.Secret.Action == "replace" || c.Secret.Value != "") {
		return true
	}
	if cfg.General.StudioPassword.Action == "replace" || cfg.Auth.SMTP.Password.Action == "replace" || cfg.Auth.Phone.Secret.Action == "replace" || cfg.Storage.SecretAccessKey.Action == "replace" {
		return true
	}
	for _, oauth := range cfg.Auth.OAuth {
		if oauth.Secret.Action == "replace" {
			return true
		}
	}
	for _, variable := range cfg.Functions.Variables {
		if variable.Value.Action == "replace" {
			return true
		}
	}
	return false
}

func (s *Store) CreateProjectWithSecrets(ctx context.Context, project contracts.Project, configuration contracts.ProjectConfiguration, mutations []SecretMutation) error {
	// Only creation accepts an omitted deployment from pre-topology callers.
	if project.Deployment == (contracts.ProjectDeployment{}) {
		project.Deployment = contracts.LocalDeployment()
	}
	if !validDeployment(project.Deployment) {
		return contracts.ErrDeploymentUnavailable
	}
	// The aggregate is authoritative; SQL projections are derived from it.
	project.Domain = configuration.General.Domain
	project.SiteURL = configuration.General.SiteURL
	project.SupabaseVersion = configuration.General.SupabaseVersion
	project.Services = configuration.Services
	servicesJSON, err := json.Marshal(configuration.Services)
	if err != nil {
		return fmt.Errorf("encode services: %w", err)
	}
	configuration.Revision = 1
	configurationJSON, err := json.Marshal(redactConfiguration(configuration))
	if err != nil {
		return fmt.Errorf("encode configuration: %w", err)
	}
	err = s.InTx(ctx, func(tx *sql.Tx) error {
		if err := checkCreationTarget(ctx, tx, project); err != nil {
			return err
		}
		// Pending edits and HA manifests hold names outside projects.
		if err := checkReservedNames(ctx, tx, project.ID, project.Slug, project.Domain); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO projects (
  id, name, slug, domain, site_url, status, health, supabase_version,
  preset, services_json, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			project.ID, project.Name, project.Slug, project.Domain, project.SiteURL,
			project.Status, project.Health, project.SupabaseVersion, project.Preset,
			string(servicesJSON), formatTime(project.CreatedAt), formatTime(project.UpdatedAt),
		)
		if err != nil {
			return fmt.Errorf("create server: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO project_configs(project_id, section, revision, config_json, created_at) VALUES (?, 'aggregate', 1, ?, ?)`, project.ID, string(configurationJSON), formatTime(project.CreatedAt)); err != nil {
			return fmt.Errorf("create initial configuration: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_configuration(project_id, config_json, updated_at) VALUES (?, ?, ?) ON CONFLICT(project_id) DO UPDATE SET config_json=excluded.config_json, updated_at=excluded.updated_at`, project.ID, string(configurationJSON), formatTime(project.CreatedAt)); err != nil {
			return fmt.Errorf("create canonical configuration: %w", err)
		}
		for _, service := range projectServiceProjection(configuration.Services) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO project_services(project_id, service, enabled, status) VALUES (?, ?, ?, 'UNKNOWN')`, project.ID, service.name, service.enabled); err != nil {
				return fmt.Errorf("create service projection %s: %w", service.name, err)
			}
		}
		for _, mutation := range mutations {
			if mutation.Delete {
				continue
			}
			if provider, ok := strings.CutPrefix(mutation.Kind, "social:"); ok {
				if contracts.SocialProviderName(provider) == "" {
					return errors.New("invalid social provider")
				}
				if err := saveSocialLogin(ctx, tx, project.ID, mutation.Kind, mutation.Envelope); err != nil {
					return err
				}
				continue
			}
			if mutation.Kind == "" {
				return errors.New("encrypted secret kind is required")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO project_secrets(project_id, kind, envelope_version, nonce, ciphertext, updated_at) VALUES (?, ?, ?, ?, ?, ?)`, project.ID, mutation.Kind, mutation.Envelope.Version, mutation.Envelope.Nonce, mutation.Envelope.Ciphertext, formatTime(project.CreatedAt)); err != nil {
				return fmt.Errorf("create encrypted secret %s: %w", mutation.Kind, err)
			}
		}
		// Revision 1 is an immutable pre-mutation snapshot too. Without these
		// rows a rollback of the first configuration operation would restore an
		// intentionally empty set even when creation supplied encrypted secrets.
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO project_secret_versions(project_id, revision, kind, envelope_version, nonce, ciphertext) SELECT project_id, 1, kind, envelope_version, nonce, ciphertext FROM project_secrets WHERE project_id = ?`, project.ID); err != nil {
			return fmt.Errorf("snapshot initial encrypted secrets: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_secret_snapshot_markers(project_id, revision, present) VALUES (?, 1, CASE WHEN EXISTS (SELECT 1 FROM project_secrets WHERE project_id = ?) THEN 1 ELSE 0 END)`, project.ID, project.ID); err != nil {
			return fmt.Errorf("create initial secret snapshot marker: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_deployments(project_id, mode, node_id, generation) VALUES (?, ?, ?, ?)`,
			project.ID, project.Deployment.Mode, project.Deployment.NodeID, project.Deployment.Generation); err != nil {
			return fmt.Errorf("create project deployment: %w", err)
		}
		return nil
	})
	return err
}

// The store enforces structural validity. The deployment strategy decides
// which valid targets can actually receive operations.
func validDeployment(d contracts.ProjectDeployment) bool {
	return (d.Mode == contracts.DeploymentModeStandalone || d.Mode == contracts.DeploymentModeHA) &&
		strings.TrimSpace(d.NodeID) != "" && d.Generation > 0
}

// LEFT JOIN keeps a project with a missing mapping visible. SQLite permits
// non-integer values in an INTEGER column. Project those as invalid too, so
// one corrupted mapping cannot break the entire list or appear routable.
const deploymentProjection = `
       CASE WHEN typeof(d.mode) = 'text' THEN d.mode ELSE '' END,
       CASE WHEN typeof(d.node_id) = 'text' THEN d.node_id ELSE '' END,
       CASE WHEN typeof(d.generation) = 'integer' THEN d.generation ELSE 0 END
FROM projects p LEFT JOIN project_deployments d ON d.project_id = p.id`

func (s *Store) GetProjectDeployment(ctx context.Context, projectID string) (contracts.ProjectDeployment, error) {
	return getProjectDeployment(ctx, s.db, projectID)
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getProjectDeployment(ctx context.Context, db rowQuerier, projectID string) (contracts.ProjectDeployment, error) {
	var d contracts.ProjectDeployment
	err := db.QueryRowContext(ctx, "SELECT "+deploymentProjection+" WHERE p.id = ?", projectID).
		Scan(&d.Mode, &d.NodeID, &d.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return contracts.ProjectDeployment{}, ErrNotFound
	}
	if err != nil {
		// A read error is retryable. Only a successfully read but unusable
		// mapping should permanently fail a queued operation.
		return contracts.ProjectDeployment{}, fmt.Errorf("read deployment: %w", err)
	}
	if !validDeployment(d) {
		return contracts.ProjectDeployment{}, contracts.ErrDeploymentUnavailable
	}
	return d, nil
}

const projectQuery = `
SELECT p.id, p.name, p.slug, p.domain, p.site_url, p.status, p.health, p.supabase_version,
       p.config_revision, p.preset, p.services_json, p.created_at, p.updated_at,` + deploymentProjection

func scanProject(row interface{ Scan(...any) error }) (contracts.Project, error) {
	var project contracts.Project
	var servicesJSON, createdAt, updatedAt string
	err := row.Scan(
		&project.ID, &project.Name, &project.Slug, &project.Domain, &project.SiteURL,
		&project.Status, &project.Health, &project.SupabaseVersion, &project.ConfigurationRevision, &project.Preset,
		&servicesJSON, &createdAt, &updatedAt,
		&project.Deployment.Mode, &project.Deployment.NodeID, &project.Deployment.Generation,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return contracts.Project{}, ErrNotFound
	}
	if err != nil {
		return contracts.Project{}, fmt.Errorf("get project: %w", err)
	}
	if !validDeployment(project.Deployment) {
		project.Deployment = contracts.ProjectDeployment{}
		project.Health = contracts.HealthUnknown
	}
	if err := json.Unmarshal([]byte(servicesJSON), &project.Services); err != nil {
		return contracts.Project{}, fmt.Errorf("decode services: %w", err)
	}
	project.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return contracts.Project{}, fmt.Errorf("parse project created time: %w", err)
	}
	project.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return contracts.Project{}, fmt.Errorf("parse project updated time: %w", err)
	}
	return project, nil
}

func (s *Store) GetProject(ctx context.Context, id string) (contracts.Project, error) {
	return scanProject(s.db.QueryRowContext(ctx, projectQuery+" WHERE p.id = ?", id))
}

func (s *Store) ListProjects(ctx context.Context) ([]contracts.Project, error) {
	rows, err := s.db.QueryContext(ctx, projectQuery+" ORDER BY p.created_at, p.id")
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()
	projects := make([]contracts.Project, 0)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

func (s *Store) UpdateProjectStatus(ctx context.Context, id string, status contracts.ProjectStatus, health contracts.HealthStatus) error {
	return s.inTargetTx(ctx, id, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE projects SET status = ?, health = ?, updated_at = ? WHERE id = ?`, status, health, formatTime(time.Now()), id)
		if err != nil {
			return fmt.Errorf("update server status: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read update result: %w", err)
		}
		if count == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	return s.inTargetTx(ctx, id, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete server metadata: %w", err)
		}
		count, _ := result.RowsAffected()
		if count == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) PutSecret(ctx context.Context, projectID, kind string, envelope secrets.Envelope) error {
	return s.PutSecretsAtomic(ctx, projectID, map[string]secrets.Envelope{kind: envelope})
}

func (s *Store) PutSecretsAtomic(ctx context.Context, projectID string, values map[string]secrets.Envelope) error {
	return s.inTargetTx(ctx, projectID, func(tx *sql.Tx) error {
		for kind, envelope := range values {
			_, err := tx.ExecContext(ctx, `
INSERT INTO project_secrets(project_id, kind, envelope_version, nonce, ciphertext, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(project_id, kind) DO UPDATE SET
  envelope_version = excluded.envelope_version,
  nonce = excluded.nonce,
  ciphertext = excluded.ciphertext,
  updated_at = excluded.updated_at`,
				projectID, kind, envelope.Version, envelope.Nonce, envelope.Ciphertext, formatTime(time.Now()),
			)
			if err != nil {
				return fmt.Errorf("store encrypted secret: %w", err)
			}
		}
		return nil
	})
}

func (s *Store) GetSecret(ctx context.Context, projectID, kind string) (secrets.Envelope, error) {
	return getSecret(ctx, s.db, projectID, kind)
}

func getSecret(ctx context.Context, db rowQuerier, projectID, kind string) (secrets.Envelope, error) {
	var envelope secrets.Envelope
	err := db.QueryRowContext(ctx, `
SELECT envelope_version, nonce, ciphertext
FROM project_secrets WHERE project_id = ? AND kind = ?`, projectID, kind).Scan(
		&envelope.Version, &envelope.Nonce, &envelope.Ciphertext,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return secrets.Envelope{}, ErrNotFound
	}
	if err != nil {
		return secrets.Envelope{}, fmt.Errorf("get encrypted secret: %w", err)
	}
	return envelope, nil
}

// ListSecretKinds returns only identifiers. Callers can explicitly decrypt the
// small set needed for a renderer without ever exposing ciphertext or values
// through normal configuration projections.
func (s *Store) ListSecretKinds(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind FROM project_secrets WHERE project_id = ? ORDER BY kind`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list encrypted secret kinds: %w", err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			return nil, fmt.Errorf("scan encrypted secret kind: %w", err)
		}
		kinds = append(kinds, kind)
	}
	return kinds, rows.Err()
}

func (s *Store) DeleteSecret(ctx context.Context, projectID, kind string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM project_secrets WHERE project_id = ? AND kind = ?`, projectID, kind)
	if err != nil {
		return fmt.Errorf("delete encrypted secret: %w", err)
	}
	if count, _ := result.RowsAffected(); count == 0 {
		return ErrNotFound
	}
	return nil
}

func formatTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}
