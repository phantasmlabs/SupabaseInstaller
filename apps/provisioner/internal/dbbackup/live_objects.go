package dbbackup

import (
	"context"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

type ObjectStatus struct {
	ProjectID   string    `json:"projectId"`
	BackupID    string    `json:"backupId"`
	CheckedAt   time.Time `json:"checkedAt"`
	Objects     int64     `json:"objects"`
	ObjectBytes int64     `json:"objectBytes"`
}

// CheckLiveObjects uses a signed base for source identity, not as the
// expected object inventory. New objects since that backup are allowed.
func (r *Repository) CheckLiveObjects(ctx context.Context, root, id string) (ObjectStatus, error) {
	if !canonicalTarget(root) || !contracts.ValidBackupID(id) {
		return ObjectStatus{}, errInvalid
	}
	if real, err := filepath.EvalSymlinks(root); err != nil || real != root {
		return ObjectStatus{}, errInvalid
	}
	b, err := r.load(filepath.Join(r.root, id), id)
	if err != nil {
		return ObjectStatus{}, ErrVerification
	}
	dir := filepath.Join(root, b.Slug)
	return checkLiveObjects(ctx, dir, b, func(c *pointCatalog) error {
		container, image, err := sourceContainer(ctx, dir, b.Slug)
		if err != nil || image != b.ImageID {
			return ErrSource
		}
		// Run fixed read-only SQL on the pinned container. Compare the numeric
		// system identifier in the same transaction before reading object metadata.
		const query = `BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY;
 SET LOCAL search_path=pg_catalog;
 SET LOCAL statement_timeout='120s';
 SELECT CASE WHEN system_identifier::text=:'system_id' THEN 'SBI_POINT|objects' ELSE 'SBI_POINT|absent' END FROM pg_control_system();
 ` + objectRowsSQL + `;
 SELECT 'SBI_POINT|end';
 ROLLBACK;`
		cmd := exec.CommandContext(ctx, "docker", "exec", "-i", "--user", "postgres", container, "psql", "-XAtqw", "-h", "/var/run/postgresql", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-v", "system_id="+b.SystemID, "-f", "-")
		cmd.Stdin = strings.NewReader(query)
		lines := &pointLines{catalog: c}
		cmd.Stdout = lines
		if err := lines.verified(cmd.Run()); err != nil {
			return ErrPointCatalog
		}
		after, _, err := sourceContainer(ctx, dir, b.Slug)
		if err != nil || after != container {
			return ErrSource
		}
		return nil
	})
}

func checkLiveObjects(ctx context.Context, dir string, b contracts.DatabaseBackup, query func(*pointCatalog) error) (ObjectStatus, error) {
	var catalog *pointCatalog
	before, err := scanPointCatalog(ctx, dir, b, nil, &catalog)
	if err != nil || !catalog.storage {
		return ObjectStatus{}, ErrPointChanged
	}
	if err := query(catalog); err != nil {
		return ObjectStatus{}, err
	}
	if len(catalog.remaining) != 0 {
		return ObjectStatus{}, ErrPointCatalog
	}
	after, err := scanPoint(ctx, dir, b, nil)
	if err != nil || !reflect.DeepEqual(before, after) {
		return ObjectStatus{}, ErrPointChanged
	}
	return ObjectStatus{ProjectID: b.ProjectID, BackupID: b.BackupID, CheckedAt: time.Now().UTC(), Objects: catalog.totals.Objects, ObjectBytes: catalog.totals.ObjectBytes}, nil
}
