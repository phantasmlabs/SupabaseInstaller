package auth

import (
	"context"
	"database/sql"
)

type ProjectGrant struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind"`
	Role string `json:"role"`
}

// ProjectDirectory returns the intersection of the current directory role,
// explicit grants and projects this Manager actually serves. Never list a
// stale binding, a project from another Manager or an arbitrary HA record.
func (s *Service) ProjectDirectory(ctx context.Context, user Identity, cluster, name string) ([]ProjectGrant, error) {
	if !user.MFA || user.Recovery || user.MustChangePassword || user.Role != "admin" && user.Role != "viewer" && user.Role != "auditor" {
		return nil, ErrUnauthenticated
	}
	rows, err := s.store.DB().QueryContext(ctx, `
 WITH available(id,name,kind) AS (
 SELECT id,name,'compose' FROM projects WHERE ?='' AND NOT EXISTS (SELECT 1 FROM k3s_social_bindings b WHERE b.id=projects.id)
 UNION ALL SELECT id,?,'cluster' FROM k3s_social_bindings WHERE id=? AND length(fingerprint)=32 AND NOT EXISTS(SELECT 1 FROM projects p WHERE p.id=k3s_social_bindings.id)
 )
 SELECT p.id,p.name,p.kind,CASE WHEN a.role='admin' THEN 'admin' WHEN g.role='auditor' AND a.role='auditor' THEN 'auditor' ELSE 'viewer' END
 FROM available p JOIN admins a ON a.id=? AND a.role=? AND a.mfa IS NOT NULL
 LEFT JOIN manager_project_access g ON g.project=p.id AND g.kind=p.kind AND g.admin_id=a.id
 WHERE a.role='admin' OR g.role IN ('viewer','auditor') ORDER BY p.name,p.id`, cluster, name, cluster, user.AdminID, user.Role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []ProjectGrant{}
	for rows.Next() {
		var p ProjectGrant
		if err = rows.Scan(&p.ID, &p.Name, &p.Kind, &p.Role); err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

func applyGrant(ctx context.Context, tx *sql.Tx, username, project, kind, role string) error {
	var id, limit string
	if tx.QueryRowContext(ctx, "SELECT id,role FROM admins WHERE username=? AND role IN ('viewer','auditor')", username).Scan(&id, &limit) != nil || role == "auditor" && limit != "auditor" {
		return ErrUnauthenticated
	}
	var ok bool
	if tx.QueryRowContext(ctx, `SELECT
 (?='cluster' AND EXISTS(SELECT 1 FROM k3s_social_bindings WHERE id=? AND length(fingerprint)=32) AND NOT EXISTS(SELECT 1 FROM projects WHERE id=?))
 OR (?='compose' AND EXISTS(SELECT 1 FROM projects WHERE id=?) AND NOT EXISTS(SELECT 1 FROM k3s_social_bindings WHERE id=?))`, kind, project, project, kind, project, project).Scan(&ok) != nil || !ok {
		return ErrInvalidCredentials
	}
	if role == "none" {
		if !one(tx.ExecContext(ctx, "DELETE FROM manager_project_access WHERE admin_id=? AND project=? AND kind=?", id, project, kind)) {
			return ErrInvalidCredentials
		}
		return nil
	}
	if !one(tx.ExecContext(ctx, `INSERT INTO manager_project_access(admin_id,project,kind,role) VALUES(?,?,?,?) ON CONFLICT(admin_id,project) DO UPDATE SET role=excluded.role WHERE kind=excluded.kind AND role!=excluded.role`, id, project, kind, role)) {
		return ErrInvalidCredentials
	}
	return nil
}
