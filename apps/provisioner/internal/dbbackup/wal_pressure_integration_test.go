//go:build integration

package dbbackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

type pressurePoint struct {
	base   contracts.DatabaseBackup
	target RecoveryTarget
}

// Runs exclusively against TestDatabaseBackupDocker's throwaway source.
// Pause collection while independent sessions generate WAL, then checkpoint,
// catch up and exercise PostgreSQL's own finite-limit invalidation.
func exerciseWALRetention(t *testing.T, ctx context.Context, r *Repository, req contracts.DatabaseBackupRequest, root, dir, id, template string, sql func(string) string) pressurePoint {
	t.Helper()
	req.BackupID = "pressure"
	b, err := r.Create(ctx, req, dir, template, false)
	if err != nil {
		t.Fatal(err)
	}
	action := func(name string) *contracts.WALArchiveStatus {
		t.Helper()
		status, err := r.ArchiveWAL(ctx, root, b.BackupID, name)
		if err != nil {
			t.Fatalf("pressure %s: %v", name, err)
		}
		return status
	}
	// Only this disposable fixture changes server-wide limits.
	setCap := func(statement, want string) {
		t.Helper()
		sql(statement)
		sql("select pg_reload_conf()")
		for i := 0; sql("show max_slot_wal_keep_size") != want; i++ {
			if i >= 10 {
				t.Fatal("test retention limit did not take effect")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	action("enable")
	defaultLimit := sql("show max_slot_wal_keep_size")
	setCap("alter system set max_slot_wal_keep_size='-1'", "-1")
	if _, err := r.ArchiveWAL(ctx, root, b.BackupID, "protect"); !errors.Is(err, ErrSlotLimit) || sql("select count(*) from pg_replication_slots where slot_name like 'sbi_wal_%'") != "0" {
		t.Fatalf("accepted unbounded retention: %v", err)
	}
	setCap("alter system reset max_slot_wal_keep_size", defaultLimit)
	action("protect")
	if action("unprotect").Retention != nil {
		t.Fatal("retention still reported after release")
	}
	// A different physical slot must survive all our operations.
	sql("select pg_create_physical_replication_slot('sbi_fixture_unrelated',false)")
	initial := action("protect")
	if initial.Retention == nil || initial.Retention.SafeBytes == nil || initial.Retention.State != "reserved" {
		t.Fatal("source retention missing")
	}
	live, err := r.activeWAL(b.ProjectID)
	if err != nil || live.Slot == nil {
		t.Fatal("missing slot binding")
	}
	slot := live.Slot.Name
	safeSQL := "select safe_wal_size from pg_replication_slots where slot_name='" + slot + "'"
	sql("create table public.sbi_pressure(worker int,n int,payload text)")
	var wg sync.WaitGroup
	const writers = 4
	failures := make(chan error, writers)
	start := time.Now()
	for worker := range writers {
		wg.Go(func() {
			statement := fmt.Sprintf("insert into public.sbi_pressure select %d,n,repeat(md5(n::text),16) from generate_series(1,20000) n", worker)
			cmd := exec.CommandContext(ctx, "docker", "exec", "--user", "postgres", id, "psql", "-U", "supabase_admin", "-d", "postgres", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-c", statement)
			if err := cmd.Run(); err != nil {
				failures <- err
			}
		})
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	target := sql("select pg_current_wal_flush_lsn()")
	sql("select pg_switch_wal()")
	sql("checkpoint")
	var left int64
	if _, err = fmt.Sscan(sql(safeSQL), &left); err != nil || left >= *initial.Retention.SafeBytes || left <= 0 {
		t.Fatalf("unexpected remaining slot budget %d", left)
	}
	if sql("select restart_lsn from pg_replication_slots where slot_name='"+slot+"'") != initial.Retention.RestartLSN {
		t.Fatal("source advanced while collection was paused")
	}
	r.pollWAL(ctx, root)
	st := action("status")
	if st.State != "archived" || st.Segments < 3 || st.Retention == nil || st.Retention.RestartLSN != st.EndLSN || st.Retention.SafeBytes == nil || *st.Retention.SafeBytes <= left {
		t.Fatalf("pressure catch-up failed: %+v", st)
	}
	t.Logf("4 concurrent writers, 80000 rows in %s, %d completed segments, safe bytes %d -> %d -> %d, acknowledged %s", elapsed.Round(time.Millisecond), st.Segments, *initial.Retention.SafeBytes, left, *st.Retention.SafeBytes, st.EndLSN)
	// The production collector never changes this setting. Reduce the cap
	// only on this disposable fixture to keep the overflow test small.
	setCap("alter system set max_slot_wal_keep_size='32MB'", "32MB")
	sql("do $$ begin for i in 1..6 loop insert into public.sbi_pressure values(99,i,'late'); perform pg_switch_wal(); end loop; end $$")
	sql("checkpoint")
	if got := sql("select wal_status from pg_replication_slots where slot_name='" + slot + "'"); got != "lost" {
		t.Fatalf("expected slot invalidation, got %q", got)
	}
	failed, err := r.ArchiveWAL(ctx, root, b.BackupID, "sync")
	if !errors.Is(err, ErrWALGap) || failed == nil || failed.State != "gap" || failed.Retention == nil || failed.Retention.State != "lost" || failed.EndLSN != st.EndLSN {
		t.Fatalf("unexpected state after source recycling: %+v %v", failed, err)
	}
	action("disable")
	if sql("select count(*) from pg_replication_slots where slot_name='"+slot+"'") != "0" || sql("select count(*) from pg_replication_slots where slot_name='sbi_fixture_unrelated'") != "1" {
		t.Fatal("incorrect slot cleanup")
	}
	t.Logf("32 MiB cap exceeded, confirmed lost slot and gap at %s, unrelated slot unchanged", failed.EndLSN)
	return pressurePoint{base: b, target: RecoveryTarget{LSN: target}}
}

func (p pressurePoint) checkRecoveredRows(t *testing.T, ctx context.Context, r *Repository) {
	t.Helper()
	head, err := r.readChain(p.base)
	if err != nil {
		t.Fatal(err)
	}
	args, err := p.target.arguments(head)
	if err != nil {
		t.Fatal(err)
	}
	err = r.recoveryInput(ctx, p.base, head, func(src io.Reader) error {
		script := verifyScript + `
test "$(psql -XAtqw -h "$work" -U supabase_admin -d postgres -c 'select count(*),count(distinct (worker,n)),count(*) filter (where payload=repeat(md5(n::text),16)) from public.sbi_pressure')" = '80000|80000|80000'
`
		command := []string{"run", "--rm", "-i", "--pull=never", "--network", "none", "--user", "postgres", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--entrypoint", "/bin/sh", p.base.ImageID, "-ec", script, "verify", p.base.SystemID}
		cmd := exec.CommandContext(ctx, "docker", append(command, args...)...)
		cmd.Stdin = src
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("restore retained prefix after source loss: %v", err)
	}
	t.Log("verified 80000 distinct records and payloads offline after loss of the source")
}
