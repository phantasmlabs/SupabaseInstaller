package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"supabase-manager/internal/contracts"
)

// Target binds a project placement to the particular Agent credential that
// admitted the operation. Local deployments never carry a node credential.
type Target struct {
	ProjectID      string
	Slug           string
	Deployment     contracts.ProjectDeployment
	NodeGeneration int64
}

type targetKey struct{}

// WithTarget carries an already authorized destination across probing,
// admission and publication. Writers recheck it in their SQLite transaction.
func WithTarget(ctx context.Context, target Target) context.Context {
	return context.WithValue(ctx, targetKey{}, target)
}

func boundTarget(ctx context.Context) (Target, bool) {
	t, ok := ctx.Value(targetKey{}).(Target)
	return t, ok
}

func (t Target) valid() bool {
	d := t.Deployment
	if strings.TrimSpace(t.ProjectID) == "" || strings.TrimSpace(t.Slug) == "" ||
		d.Mode != contracts.DeploymentModeStandalone || d.Generation < 1 {
		return false
	}
	if d.NodeID == contracts.LocalNodeID {
		return d == contracts.LocalDeployment() && t.NodeGeneration == 0
	}
	return validNodeID(d.NodeID) && t.NodeGeneration > 0
}

// ResolveTarget reads current placement and the operation's original
// binding in one snapshot. Only a lookup without an operation may return
// ErrNotFound. A missing or detached operation must never be rerouted.
func (s *Store) ResolveTarget(ctx context.Context, projectID, operationID string) (Target, error) {
	return resolveTarget(ctx, s.db, projectID, operationID)
}

// RecordNodeInstallation is monotonic for the life of a deployment. Keep it
// across retries, Agent credential rotation, and runtime-only deletion.
func (s *Store) RecordNodeInstallation(ctx context.Context, projectID, operationID string) error {
	target, ok := boundTarget(ctx)
	if !ok || target.NodeGeneration == 0 || operationID == "" {
		return contracts.ErrDeploymentUnavailable
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := checkBoundTarget(ctx, tx, projectID, operationID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE project_deployments SET runtime_initialized=1 WHERE project_id=?`, projectID)
		return err
	})
}

func (s *Store) NodeRuntimeInitialized(ctx context.Context, t Target) (bool, error) {
	var initialized bool
	err := s.db.QueryRowContext(ctx, `SELECT d.runtime_initialized FROM project_deployments d
		JOIN project_target_state p ON p.project_id=d.project_id
		WHERE p.project_id=? AND p.slug=? AND p.mode=? AND p.node_id=? AND p.generation=? AND p.node_generation=?`,
		t.ProjectID, t.Slug, t.Deployment.Mode, t.Deployment.NodeID, t.Deployment.Generation, t.NodeGeneration).Scan(&initialized)
	if errors.Is(err, sql.ErrNoRows) {
		return false, contracts.ErrDeploymentUnavailable
	}
	return initialized, err
}

func resolveTarget(ctx context.Context, db rowQuerier, projectID, operationID string) (Target, error) {
	expected, bound := boundTarget(ctx)
	query := `SELECT t.project_id,t.slug,t.mode,t.node_id,t.generation,COALESCE(t.node_generation,0)
		FROM project_target_state t WHERE t.project_id=?`
	args := []any{projectID}
	if operationID != "" {
		query += ` AND EXISTS (
			SELECT 1 FROM operations o JOIN operation_targets b ON b.operation_id=o.id
			WHERE o.id=? AND o.project_id=t.project_id AND
				(b.project_id,b.slug,b.mode,b.node_id,b.generation,b.node_generation) =
				(t.project_id,t.slug,t.mode,t.node_id,t.generation,t.node_generation)
		)`
		args = append(args, operationID)
	}
	var t Target
	err := db.QueryRowContext(ctx, query, args...).Scan(&t.ProjectID, &t.Slug, &t.Deployment.Mode,
		&t.Deployment.NodeID, &t.Deployment.Generation, &t.NodeGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		if operationID == "" && !bound {
			return Target{}, ErrNotFound
		}
		return Target{}, contracts.ErrDeploymentUnavailable
	}
	if err != nil {
		return Target{}, fmt.Errorf("resolve project target: %w", err)
	}
	if !t.valid() || (bound && expected != t) {
		return Target{}, contracts.ErrDeploymentUnavailable
	}
	return t, nil
}

func checkBoundTarget(ctx context.Context, tx *sql.Tx, projectID, operationID string) error {
	if _, ok := boundTarget(ctx); !ok {
		return nil
	}
	_, err := resolveTarget(ctx, tx, projectID, operationID)
	return err
}

// A successful Agent response may race a credential rotation or project
// reassignment. Recheck the original binding in the publishing transaction.
func (s *Store) inTargetTx(ctx context.Context, projectID string, fn func(*sql.Tx) error) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := checkBoundTarget(ctx, tx, projectID, ""); err != nil {
			return err
		}
		return fn(tx)
	})
}

// The mapping does not exist yet. Compare the proposed project directly,
// then fence the Agent generation before inserting any project metadata.
func checkCreationTarget(ctx context.Context, tx *sql.Tx, p contracts.Project) error {
	expected, ok := boundTarget(ctx)
	if !ok {
		return nil
	}
	if !expected.valid() || expected.ProjectID != p.ID || expected.Slug != p.Slug || expected.Deployment != p.Deployment {
		return contracts.ErrDeploymentUnavailable
	}
	if expected.NodeGeneration == 0 {
		return nil
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_nodes WHERE id=? AND generation=? AND state='active')`,
		expected.Deployment.NodeID, expected.NodeGeneration).Scan(&active); err != nil {
		return fmt.Errorf("check project creation target: %w", err)
	}
	if !active {
		return contracts.ErrDeploymentUnavailable
	}
	return nil
}
