//go:build integration

package dbbackup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestSyncExportDocker(t *testing.T) {
	backupDockerFixture(t, func(t *testing.T, ctx context.Context, repo *Repository, req contracts.DatabaseBackupRequest, _ contracts.ProjectSecrets, dir, id, key string, destroy func()) {
		b, err := repo.Create(ctx, req, dir, strings.Repeat("2", 64), false)
		if err != nil {
			t.Fatal(err)
		}
		archive := func(action string) {
			t.Helper()
			if _, err := repo.ArchiveWAL(ctx, filepath.Dir(dir), b.BackupID, action); err != nil {
				t.Fatal(action, err)
			}
		}
		sql := func(s string) string {
			t.Helper()
			result, err := output(ctx, "exec", "--user", "postgres", id, "psql", "-U", "supabase_admin", "-d", "postgres", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-c", s)
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(result)
		}
		archive("enable")
		sql("update public.sbi_before_backup set n=222")
		archive("switch")
		target := newExportTarget(t)
		first, err := repo.SyncExport(ctx, b.BackupID, target)
		if err != nil || !first.Created || first.Segments == 0 {
			t.Fatalf("initial sync: %+v %v", first, err)
		}
		original, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		sql("update public.sbi_before_backup set n=333")
		lsn := sql("select pg_current_wal_flush_lsn()")
		archive("switch")
		next, err := repo.SyncExisting(ctx, b.BackupID, target, original)
		if err != nil || next.Created || next.CopiedSegments == 0 || next.Segments != first.Segments+next.CopiedSegments {
			t.Fatalf("append: %+v %v", next, err)
		}
		archive("disable")
		destroy()
		offline, err := Open(target, key, Docker{})
		if err != nil {
			t.Fatal(err)
		}
		result, err := offline.VerifyWAL(ctx, b.BackupID, &RecoveryTarget{LSN: lsn})
		if err != nil || result.Replay == nil || result.Segments != next.Segments {
			t.Fatalf("offline replay: %+v %v", result, err)
		}
	})
}
