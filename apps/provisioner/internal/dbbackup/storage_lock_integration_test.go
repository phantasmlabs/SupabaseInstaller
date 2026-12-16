//go:build integration

package dbbackup

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

// This wrapper probes the real source inside the capture, then again just
// before the separate verifier starts. Only the disposable fixture uses it.
type lockProbeEngine struct {
	Docker
	beforeBase   func(context.Context) error
	beforeVerify func(context.Context) error
}

func (p lockProbeEngine) Capture(ctx context.Context, dir string, b *contracts.DatabaseBackup, dst io.Writer) error {
	if err := p.beforeBase(ctx); err != nil {
		return err
	}
	return p.Docker.Capture(ctx, dir, b, dst)
}

func (p lockProbeEngine) verifyCatalog(ctx context.Context, b contracts.DatabaseBackup, src io.Reader, catalog *pointCatalog) error {
	if err := p.beforeVerify(ctx); err != nil {
		return err
	}
	return p.Docker.verifyCatalog(ctx, b, src, catalog)
}

func exerciseStorageCoordination(t *testing.T, ctx context.Context, r *Repository, req contracts.DatabaseBackupRequest, dir, id, template string) {
	t.Helper()
	if !req.CoordinateStorage || !strings.HasPrefix(req.Slug, "sbi-test-") || filepath.Base(dir) != req.Slug {
		t.Fatal("coordination probe is restricted to the disposable database")
	}
	query := func(ctx context.Context, sql string) (string, error) {
		return output(ctx, "exec", "--user", "postgres", id, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", sql)
	}
	// NOWAIT also distinguishes an actual write lock from a hung client.
	writable := func(ctx context.Context) error {
		out, err := query(ctx, `BEGIN;
		LOCK TABLE storage.buckets, storage.objects IN ROW EXCLUSIVE MODE NOWAIT;
		UPDATE storage.objects SET version=version;
		UPDATE storage.buckets SET id=id;
		ROLLBACK;
		SELECT 'WRITABLE';`)
		if err != nil || out != "WRITABLE" {
			return errors.New("source remained blocked")
		}
		return nil
	}
	locked := func(ctx context.Context) error {
		out, err := query(ctx, `BEGIN;
		SET LOCAL lock_timeout='150ms';
		SET LOCAL statement_timeout='3s';
		SELECT count(*) FROM storage.objects;
		SELECT count(*) FROM storage.buckets;
		INSERT INTO public.sbi_before_backup VALUES (31415);
		DO $probe$
		BEGIN
		 BEGIN
		  UPDATE storage.objects SET name='must-not-commit';
		  RAISE EXCEPTION 'object write succeeded';
		 EXCEPTION WHEN lock_not_available THEN NULL; END;
		 BEGIN
		  UPDATE storage.buckets SET id='must-not-commit';
		  RAISE EXCEPTION 'bucket write succeeded';
		 EXCEPTION WHEN lock_not_available THEN NULL; END;
		END $probe$;
		ROLLBACK;
		SELECT 'BLOCKED';`)
		if err != nil || out != "1\n1\nBLOCKED" {
			return errors.New("unexpected read/write behavior while locked")
		}
		return nil
	}
	test := func(name string, work func(context.Context) error, want error) {
		t.Helper()
		bad := req
		bad.BackupID = name
		r.engine = lockProbeEngine{beforeBase: work, beforeVerify: writable}
		defer func() { r.engine = Docker{} }()
		_, err := r.Create(ctx, bad, dir, template, false)
		if !errors.Is(err, want) {
			t.Fatalf("%s got %v, want %v", name, err, want)
		}
		if _, err = os.Lstat(filepath.Join(r.root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s published an unverified point", name)
		}
		if err = writable(ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	test("capture-failure", func(context.Context) error { return ErrReplication }, ErrReplication)

	// Disconnect only the one coordination session in this fresh fixture.
	// The monitor must cancel an in-flight capture without waiting for EOF
	// from the database backup stream.
	test("lost-session", func(work context.Context) error {
		out, err := query(ctx, `SELECT pg_terminate_backend(pid,2000) FROM pg_stat_activity
		 WHERE application_name='sbi_storage_coordination' AND datname=current_database() AND backend_type='client backend'`)
		if err != nil || out != "t" {
			t.Fatal("could not interrupt the fixture lock session")
		}
		select {
		case <-work.Done():
			return work.Err()
		case <-time.After(10 * time.Second):
			t.Fatal("lost lock did not cancel the capture")
			return nil
		}
	}, ErrCoordination)

	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	r.engine = lockProbeEngine{beforeBase: func(work context.Context) error {
		cancel()
		<-work.Done()
		return work.Err()
	}, beforeVerify: writable}
	aborted := req
	aborted.BackupID = "canceled"
	if _, err := r.Create(canceled, aborted, dir, template, false); !errors.Is(err, ErrCoordination) {
		t.Fatalf("canceled lock result %v", err)
	}
	if _, err := os.Lstat(filepath.Join(r.root, aborted.BackupID)); !errors.Is(err, os.ErrNotExist) || writable(ctx) != nil {
		t.Fatal("canceled capture left a lock or artifact")
	}
	r.engine = Docker{}

	// Establish a real pre-existing writer and hold it until the independent
	// five-second lock timeout fires. EOF then rolls the writer back.
	writerCtx, stopWriter := context.WithTimeout(ctx, 15*time.Second)
	defer stopWriter()
	cmd := exec.CommandContext(writerCtx, "docker", "exec", "-i", "--user", "postgres", id, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-f", "-")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		t.Fatal("start fixture writer")
	}
	defer func() {
		_ = in.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	}()
	if _, err = io.WriteString(in, "BEGIN; UPDATE storage.objects SET name=name; SELECT 'WRITER';\n"); err != nil {
		t.Fatal(err)
	}
	var ready [7]byte
	if _, err = io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "WRITER\n" {
		t.Fatal("writer unavailable")
	}
	contended := req
	contended.BackupID = "contended"
	if _, err = r.Create(ctx, contended, dir, template, false); !errors.Is(err, ErrCoordination) {
		t.Fatalf("accepted a busy source: %v", err)
	}
	if _, err = os.Lstat(filepath.Join(r.root, contended.BackupID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("busy source was published")
	}
	_ = in.Close()
	if cmd.Wait() != nil || writable(ctx) != nil {
		t.Fatal("contended source did not recover")
	}

	r.engine = lockProbeEngine{beforeBase: func(work context.Context) error {
		if os.Getenv("SBI_TEST_BACKUP_IMAGE") == "supabase/postgres:17.6.1.136" {
			// Cross the 15s idle timeout so this test needs successful proof
			// heartbeats, not just successful acquisition and rollback.
			select {
			case <-work.Done():
				return work.Err()
			case <-time.After(16 * time.Second):
			}
			t.Log("held metadata lock across the 15s idle timeout with live proof heartbeats")
		}
		return locked(work)
	}, beforeVerify: writable}
	t.Log("no publication after capture failure, lost session, cancellation or busy writer; both Storage tables writable after each")
}
