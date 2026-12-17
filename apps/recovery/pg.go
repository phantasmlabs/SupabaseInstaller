package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func run(ctx context.Context, cmd string, args ...string) error {
	c := exec.CommandContext(ctx, cmd, args...)
	c.Stderr = os.Stderr
	return c.Run()
}
func verify(ctx context.Context, d string) error {
	return run(ctx, "pg_verifybackup", "--exit-on-error", d)
}
func capture(ctx context.Context, id string) error {
	d, e := os.MkdirTemp(".", "capture-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(d)
	if e = run(ctx, "pg_basebackup", "-w", "-D", d, "-X", "stream", "--checkpoint=fast", "--manifest-checksums=SHA256"); e != nil {
		return e
	}
	if e = verify(ctx, d); e != nil {
		return e
	}
	return archive(d, id)
}

// Never reuse source replication, archive commands, passwords or TCP listeners.
func recoverCopy(ctx context.Context, p Policy, b Entry, remote bool) (string, error) {
	d, e := os.MkdirTemp(".", "stage-")
	if e != nil {
		return "", e
	}
	defer os.RemoveAll(d)
	d, _ = filepath.Abs(d)
	if remote {
		e = download(ctx, p, b.ID, d)
	} else if b.Legacy {
		e = os.CopyFS(d, os.DirFS("/legacy/"+b.ID))
	} else {
		var f *os.File
		f, e = os.Open(b.ID + ".sio")
		if e == nil {
			defer f.Close()
			e = unpack(f, b.ID, d)
		}
	}
	if e != nil {
		return "", e
	}
	if e = verify(ctx, d); e != nil {
		return "", e
	}
	for _, n := range []string{"standby.signal", "recovery.signal", "postgresql.auto.conf", "postgresql.conf", "pg_hba.conf", "pg_ident.conf"} {
		if e = os.Remove(filepath.Join(d, n)); e != nil && !os.IsNotExist(e) {
			return "", e
		}
	}
	for n, v := range map[string]string{"pg_hba.conf": "local all all trust\n", "pg_ident.conf": "", "postgresql.conf": `listen_addresses=''
unix_socket_directories='.'
archive_mode=off
max_connections=500
max_prepared_transactions=100
max_wal_senders=32
max_worker_processes=64
max_locks_per_transaction=256
shared_buffers='32MB'
autovacuum=off
`} {
		if e = os.WriteFile(filepath.Join(d, n), []byte(v), 0600); e != nil {
			return "", e
		}
	}
	if e = run(ctx, "pg_ctl", "-D", d, "-l", d+"/restore.log", "-w", "-t", "120", "start"); e != nil {
		f, err := os.Open(d + "/restore.log")
		if err == nil {
			io.Copy(os.Stderr, io.LimitReader(f, 1024))
			f.Close()
		}
		return "", e
	}
	user := os.Getenv("RESTORE_USER")
	if user == "" {
		user = "postgres"
	}
	c := exec.CommandContext(ctx, "psql", "-XAtw", "-h", d, "-p", "5432", "-U", user, "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", "SELECT NOT pg_is_in_recovery() AND EXISTS(SELECT FROM pg_database)")
	out, err := c.Output()
	stop, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if e = run(stop, "pg_ctl", "-D", d, "-m", "fast", "-w", "stop"); e != nil {
		return "", e
	}
	if err != nil || strings.TrimSpace(string(out)) != "t" {
		return "", errors.New("database probe failed")
	}
	name := "restored-" + b.ID + "-" + filepath.Base(d)[6:]
	return name, os.Rename(d, name)
}
