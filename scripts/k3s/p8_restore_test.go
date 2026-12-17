//go:build integration && p8restore

// p8_restore.py overlays this test into dbbackup for the dedicated lab only.
package dbbackup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestP8IsolatedRestore(t *testing.T) {
	backupDockerFixture(t, func(t *testing.T, ctx context.Context, source *Repository, req contracts.DatabaseBackupRequest, _ contracts.ProjectSecrets, dir, id, key string, destroy func()) {
		req.BackupID = "p8restore"
		sql := func(server, stmt string) string {
			t.Helper()
			args := []string{"exec", "--user", "postgres", server, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1"}
			if server != id {
				args = append(args, "-h", "/tmp")
			}
			out, err := output(ctx, append(args, "-c", stmt)...)
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(out)
		}
		sql(id, `CREATE TABLE public.p8_orders(id int PRIMARY KEY,amount int NOT NULL);
 CREATE TABLE public.p8_stock(stock int NOT NULL CHECK(stock>=0));
 INSERT INTO public.p8_stock VALUES (2000);`)
		purchase := func(first, last string) {
			sql(id, "BEGIN; INSERT INTO public.p8_orders SELECT i, 10*i FROM generate_series("+first+","+last+") i; UPDATE public.p8_stock SET stock=stock-("+last+"-"+first+"+1); COMMIT;")
		}
		purchase("1", "100")
		began := time.Now()
		b, err := source.Create(ctx, req, dir, strings.Repeat("2", 64), false)
		if err != nil {
			t.Fatal(err)
		}
		archive := func(action string) {
			t.Helper()
			if _, err := source.ArchiveWAL(ctx, filepath.Dir(dir), b.BackupID, action); err != nil {
				t.Fatal(action, err)
			}
		}
		archive("enable")
		purchase("101", "500")
		archive("switch")
		dest := newExportTarget(t)
		base, err := source.SyncExport(ctx, b.BackupID, dest)
		if err != nil || !base.Created || base.Segments == 0 {
			t.Fatal("independent export failed", err)
		}
		pin, err := os.Stat(dest)
		if err != nil {
			t.Fatal(err)
		}
		purchase("501", "1000")
		lastAck := time.Now()
		point := &RecoveryTarget{LSN: sql(id, "select pg_current_wal_flush_lsn()")}
		archive("switch")
		next, err := source.SyncExisting(ctx, b.BackupID, dest, pin)
		if err != nil || next.CopiedSegments == 0 || next.Created || next.Segments != base.Segments+next.CopiedSegments {
			t.Fatal("incremental sync failed", err)
		}
		archive("disable")
		backupMS := time.Since(began).Milliseconds()
		// Hold the independent key separately from the exported archive.
		offlineKey := filepath.Join(t.TempDir(), "key")
		material, err := os.ReadFile(key)
		if err != nil || os.WriteFile(offlineKey, material, 0600) != nil {
			t.Fatal("could not isolate key")
		}
		purchase("1001", "1001")
		const audit = "SELECT count(*),sum(amount),(SELECT stock FROM public.p8_stock),count(*) FILTER (WHERE id NOT BETWEEN 1 AND 1000 OR amount<>10*id) FROM public.p8_orders"
		if sql(id, audit) != "1001|5015010|999|1" {
			t.Fatal("source accounting failed")
		}
		fault := time.Now()
		destroy()
		for _, p := range []string{key, filepath.Join(source.root, b.BackupID), dir} {
			if err := os.Rename(p, p+".offline"); err != nil {
				t.Fatal(err)
			}
		}
		independent, err := Open(dest, offlineKey, Docker{})
		if err != nil {
			t.Fatal(err)
		}
		target := newExportTarget(t)
		result, err := independent.RestoreDatabase(ctx, b.BackupID, target, point)
		if err != nil {
			t.Fatal("offline restore failed", err)
		}
		defer func() {
			clean, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			result.abandon(clean)
			if result.volumeOK(clean) {
				t.Error("restore volume cleanup failed")
			}
		}()
		if result.PITR == nil || result.PITR.Target != *point || result.PITR.Segments != next.Segments || result.State != "stopped" {
			t.Fatal("invalid replay receipt")
		}
		if _, err := ManageRecovery(ctx, offlineKey, target, "start"); err != nil {
			t.Fatal(err)
		}
		if sql(result.Container, audit) != "1000|5005000|1000|0" {
			t.Fatal("offline accounting failed")
		}
		if sql(result.Container, "INSERT INTO public.sbi_before_backup VALUES(42) RETURNING n") != "42" {
			t.Fatal("write failed")
		}
		rto := time.Since(fault)
		if _, err := ManageRecovery(ctx, offlineKey, target, "stop"); err != nil {
			t.Fatal(err)
		}
		if _, err := ManageRecovery(ctx, offlineKey, target, "verify"); err != nil {
			t.Fatal(err)
		}
		// Mutate independent copies only after the timed recovery. Exercise the
		// actual restore path, not just a stand-alone checksum.
		reject := func(path string) {
			t.Helper()
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var buf [1]byte
			if _, err = f.ReadAt(buf[:], 64); err != nil {
				t.Fatal(err)
			}
			if _, err = f.WriteAt([]byte{buf[0] ^ 1}, 64); err != nil {
				t.Fatal(err)
			}
			bad := newExportTarget(t)
			unexpected, err := independent.RestoreDatabase(ctx, b.BackupID, bad, point)
			if err == nil {
				unexpected.abandon(ctx)
				t.Fatal("corrupt export accepted")
			}
			if !errors.Is(err, ErrVerification) && !errors.Is(err, ErrWALGap) {
				t.Fatal("unexpected rejection", err)
			}
			if _, err = os.Lstat(bad); !os.IsNotExist(err) {
				t.Fatal("invalid target published")
			}
			if _, err = f.WriteAt(buf[:], 64); err != nil {
				t.Fatal(err)
			}
		}
		reject(filepath.Join(dest, b.BackupID, artifact))
		reject(filepath.Join(independent.walDir(b), walName(b.Timeline, firstSegment(b)+next.Segments-1)+".enc"))
		evidence := map[string]any{"image": os.Getenv("SBI_TEST_BACKUP_IMAGE"), "image_id": b.ImageID, "base_bytes": b.Bytes, "segments": next.Segments,
			"incremental_segments": next.CopiedSegments, "export_and_backup_ms": backupMS, "rpo_ms": fault.Sub(lastAck).Milliseconds(),
			"rto_ms": rto.Milliseconds(), "source_orders": 1001, "restored_orders": 1000, "restored_amount": 5005000, "restored_stock": 1000,
			"tail_orders_outside_export": 1, "target_lsn": point.LSN, "replay_lsn": result.PITR.Replay.ReplayLSN,
			"base_corruption_rejected": true, "wal_corruption_rejected": true, "write_verified": true}
		raw, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("P8_REPORT %s", raw)
	})
}
