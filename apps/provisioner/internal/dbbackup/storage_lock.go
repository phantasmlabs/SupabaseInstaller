package dbbackup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

var ErrCoordination = errors.New("storage metadata coordination failed")

type storageCoordinator interface {
	withStorageLock(context.Context, string, *contracts.DatabaseBackup, func(context.Context) error) (int64, error)
}

func (r *Repository) SupportsStorageCoordination() bool {
	_, ok := r.engine.(storageCoordinator)
	return ok
}

// Only this one psql session holds the lock. No role, permission, trigger or
// persistent setting is changed. SET transaction_timeout precedes BEGIN so
// PostgreSQL owns the deadline even if both Manager and Provisioner disappear.
const acquireStorageSQL = `
SET search_path = pg_catalog;
SET application_name = 'sbi_storage_coordination';
SET transaction_timeout = '%dms';
SET idle_in_transaction_session_timeout = '15s';
SET lock_timeout = '5s';
SET statement_timeout = '8s';
BEGIN;
LOCK TABLE ONLY storage.buckets, ONLY storage.objects IN SHARE MODE;
`

// A successful query alone is insufficient: require both locks on the same
// permanent source tables and the same PostgreSQL backend throughout capture.
const storageProofSQL = `
SELECT coalesce((SELECT 'SBI_LOCK|' || system_identifier::text || '|' || pg_backend_pid()::text
  FROM pg_control_system()
 WHERE current_setting('server_version_num')::int / 10000 = 17
   AND NOT pg_is_in_recovery()
   AND current_setting('data_directory') = '/var/lib/postgresql/data'
   AND 2 = (SELECT count(DISTINCT c.oid) FROM pg_locks l JOIN pg_class c ON c.oid=l.relation
            WHERE l.pid = pg_backend_pid() AND l.granted AND l.mode = 'ShareLock'
              AND l.locktype = 'relation' AND c.relkind = 'r' AND c.relpersistence = 'p'
              AND NOT c.relhassubclass
              AND c.oid IN ('storage.buckets'::regclass, 'storage.objects'::regclass))), 'SBI_INVALID');
`

const releaseStorageSQL = `
ROLLBACK;
SELECT 'SBI_RELEASED';
\q
`

type storageSession struct {
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	in       io.WriteCloser
	out      *bufio.Scanner
	identity string
	started  time.Time
}

// Round trips have a separate host-side deadline. Killing the Docker client
// cannot be relied on to kill its exec'd process, hence the server timeouts.
func (s *storageSession) query(sql string) string {
	timer := time.AfterFunc(12*time.Second, s.cancel)
	defer timer.Stop()
	if _, err := io.WriteString(s.in, sql); err != nil || !s.out.Scan() {
		return ""
	}
	return s.out.Text()
}

func (s *storageSession) close() {
	s.cancel()
	_ = s.in.Close()
	if s.cmd.ProcessState == nil {
		_ = s.cmd.Wait()
	}
}

func acquireStorage(ctx context.Context, id string) (*storageSession, string, error) {
	if ctx.Err() != nil || !dockerID.MatchString(id) {
		return nil, "", ErrCoordination
	}
	// A canceled caller still needs a live pipe for a best-effort ROLLBACK.
	sessionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), contracts.MaxStorageLockMS*time.Millisecond)
	cmd := exec.CommandContext(sessionCtx, "docker", "exec", "--interactive", "--user", "postgres", id,
		"psql", "-XAtqw", "-h", "/var/run/postgresql", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-f", "-")
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, "", ErrCoordination
	}
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		cancel()
		_ = in.Close()
		if out != nil {
			_ = out.Close()
		}
		return nil, "", ErrCoordination
	}
	s := &storageSession{cmd: cmd, in: in, out: bufio.NewScanner(out), cancel: cancel}
	s.out.Buffer(make([]byte, 256), 256)
	cancelAcquire := context.AfterFunc(ctx, cancel)
	s.identity = s.query(fmt.Sprintf(acquireStorageSQL, contracts.MaxStorageLockMS) + storageProofSQL)
	s.started = time.Now()
	fields := strings.Split(s.identity, "|")
	if !cancelAcquire() || ctx.Err() != nil || len(fields) != 3 || fields[0] != "SBI_LOCK" {
		s.close()
		return nil, "", ErrCoordination
	}
	system, es := strconv.ParseUint(fields[1], 10, 64)
	pid, ep := strconv.ParseUint(fields[2], 10, 32)
	if es != nil || system == 0 || ep != nil || pid == 0 {
		s.close()
		return nil, "", ErrCoordination
	}
	return s, fields[1], nil
}

// Only the monitor goroutine accesses the pipes after acquisition. Recheck
// immediately before rollback, even for a capture shorter than one heartbeat.
func (s *storageSession) monitor(ctx context.Context, finish <-chan struct{}) int64 {
	defer s.close()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.query(releaseStorageSQL)
			return 0
		case <-ticker.C:
			if s.query(storageProofSQL) != s.identity {
				return 0
			}
		case <-finish:
			if s.query(storageProofSQL) != s.identity || s.query(releaseStorageSQL) != "SBI_RELEASED" {
				return 0
			}
			ms := max(1, time.Since(s.started).Milliseconds())
			timer := time.AfterFunc(5*time.Second, s.cancel)
			defer timer.Stop()
			_ = s.in.Close()
			if s.out.Scan() || s.out.Err() != nil || s.cmd.Wait() != nil || ctx.Err() != nil {
				return 0
			}
			return ms
		}
	}
}

func (Docker) withStorageLock(ctx context.Context, dir string, b *contracts.DatabaseBackup, capture func(context.Context) error) (int64, error) {
	if b.Scope != contracts.BackupScopeLocal || !b.CoordinateStorage || !b.DatabaseBackupRequest.Valid() {
		return 0, ErrCoordination
	}
	id, image, err := sourceContainer(ctx, dir, b.Slug)
	if err != nil {
		return 0, ErrCoordination
	}
	session, system, err := acquireStorage(ctx, id)
	if err != nil {
		return 0, err
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	finish := make(chan struct{})
	result := make(chan int64, 1)
	go func() {
		ms := session.monitor(work, finish)
		cancel()
		result <- ms
	}()
	err = capture(work)
	if err == nil {
		current, currentImage, checkErr := sourceContainer(work, dir, b.Slug)
		if checkErr != nil || current != id || currentImage != image || b.SystemID != system || b.ImageID != image {
			err = ErrCoordination
		}
	}
	close(finish)
	ms := <-result
	if ms == 0 || ms > contracts.MaxStorageLockMS || ctx.Err() != nil {
		return 0, ErrCoordination
	}
	return ms, err
}
