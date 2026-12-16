//go:build integration

package dbbackup

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestPersistentPITRDocker(t *testing.T) {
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
		sql := func(stmt string) string {
			t.Helper()
			out, err := output(ctx, "exec", "--user", "postgres", id, "psql", "-U", "supabase_admin", "-d", "postgres", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-c", stmt)
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(out)
		}
		archive("enable")
		sql("update public.sbi_before_backup set n=222")
		lsn := sql("select pg_current_wal_flush_lsn()")
		at := sql(`select to_char(clock_timestamp() at time zone 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`)
		sql("select pg_switch_wal()")
		sql("update public.sbi_before_backup set n=999")
		archive("switch")
		archive("disable")
		destroy()
		bin := filepath.Join(t.TempDir(), "provisioner")
		if err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/provisioner").Run(); err != nil {
			t.Fatal(err)
		}
		copyDir := newExportTarget(t)
		if _, err := repo.Export(ctx, b.BackupID, copyDir); err != nil {
			t.Fatal(err)
		}
		restore := func(dest string, extra ...string) (RecoveryStatus, error) {
			cmd := exec.CommandContext(ctx, bin, append([]string{"restore-database", "--id", b.BackupID, "--target", dest}, extra...)...)
			cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "DATABASE_BACKUP_ROOT=" + copyDir, "DATABASE_BACKUP_KEY_FILE=" + key}
			var status RecoveryStatus
			out, err := cmd.Output()
			if err == nil {
				err = json.Unmarshal(out, &status)
			}
			return status, err
		}
		unreachable := newExportTarget(t)
		if _, err := restore(unreachable, "--target-time", "2099-01-01T00:00:00Z"); err == nil {
			t.Fatal("unreachable target published")
		}
		if _, err := os.Stat(unreachable); !os.IsNotExist(err) {
			t.Fatal("failed recovery left target")
		}
		for _, tc := range []struct {
			name, want string
			args       []string
		}{{"lsn", "222", []string{"--target-lsn", lsn}}, {"time", "222", []string{"--target-time", at}}, {"base", "1437", nil}} {
			t.Run(tc.name, func(t *testing.T) {
				dest := newExportTarget(t)
				status, err := restore(dest, tc.args...)
				if err != nil {
					t.Fatal("restore CLI", err)
				}
				defer func() {
					cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					status.abandon(cleanup)
				}()
				if status.Backup != b || status.State != "stopped" || status.Format != databaseRecoveryFormat || (status.PITR == nil) != (tc.args == nil) || status.PITR != nil && !status.PITR.valid(b) {
					t.Fatal("invalid recovery evidence")
				}
				if _, err := restore(dest, tc.args...); err == nil {
					t.Fatal("overwrote published recovery")
				}
				if err := os.Rename(copyDir, copyDir+".offline"); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.Rename(copyDir+".offline", copyDir); err != nil {
						t.Fatal(err)
					}
				}()
				for _, op := range []string{"verify", "start", "stop", "start", "stop", "verify"} {
					got, err := ManageRecovery(ctx, key, dest, op)
					if err != nil || got.Volume != status.Volume {
						t.Fatalf("%s: %v", op, err)
					}
					if op == "start" {
						row, err := output(ctx, "exec", "--user", "postgres", got.Container, "psql", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres", "-XAtqw", "-c", "select n from public.sbi_before_backup")
						if err != nil || row != tc.want {
							t.Fatalf("got %q want %q (%v)", row, tc.want, err)
						}
					}
				}
			})
		}
	})
}
