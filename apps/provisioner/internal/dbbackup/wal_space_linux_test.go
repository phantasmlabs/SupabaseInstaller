//go:build integration && linux

package dbbackup

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Only the isolated, capacity-limited tmpfs created by the Docker harness.
// Do not simulate disk exhaustion on a host volume.
func TestWALBoundedFilesystem(t *testing.T) {
	if os.Getenv("SBI_WAL_TMPFS_TEST") != "1" {
		t.Skip("requires the disposable WAL storage harness")
	}
	var fs syscall.Statfs_t
	if os.TempDir() != "/tmp" || syscall.Statfs("/tmp", &fs) != nil || fs.Type != 0x01021994 || fs.Blocks*uint64(fs.Bsize) != 3<<20 {
		t.Fatal("expected an isolated 3 MiB tmpfs")
	}
	for _, phase := range []string{"segment", "head"} {
		t.Run(phase, func(t *testing.T) {
			r, s, b := retentionRepository(t)
			ctx := t.Context()
			if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "protect"); err != nil {
				t.Fatal(err)
			}
			s.closed = 4
			filler := filepath.Join(r.root, "temporary-reservation")
			if phase == "segment" {
				// A full 16 MiB segment of incompressible bytes cannot fit.
				s.payload = rand.Reader
			} else {
				// Consume the bounded filesystem only after the encrypted
				// segment has been published, before committing the head.
				s.afterStream = func() {
					f, err := os.Create(filler)
					if err != nil {
						t.Fatal(err)
					}
					_, err = io.CopyN(f, zeroBytes{}, 4<<20)
					_ = f.Close()
					if !errors.Is(err, syscall.ENOSPC) {
						t.Fatalf("expected ENOSPC: %v", err)
					}
				}
			}
			if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "sync"); !errors.Is(err, ErrStorage) || s.advances != 0 {
				t.Fatalf("acknowledged a failed %s write: %v", phase, err)
			}
			head, err := r.readChain(b)
			if err != nil || head.Segments != 0 || head.EndLSN != "" {
				t.Fatal("failed write advanced the archive")
			}
			if phase == "head" {
				if err = os.Remove(filler); err != nil {
					t.Fatal(err)
				}
			}
			s.payload = nil
			s.afterStream = nil
			st, err := r.ArchiveWAL(ctx, "", b.BackupID, "sync")
			if err != nil || st.Segments != 1 || st.Retention.RestartLSN != "0/4000000" || s.advances != 1 {
				t.Fatalf("failed to resume %s: %v", phase, err)
			}
			if phase == "head" && s.reads != 1 || phase == "segment" && s.reads != 2 {
				t.Fatal("wrong replay of interrupted write")
			}
			if _, err = r.VerifyWAL(ctx, b.BackupID, nil); err != nil {
				t.Fatal(err)
			}
			if pending, err := filepath.Glob(filepath.Join(r.walDir(b), ".partial-*")); err != nil || len(pending) != 0 {
				t.Fatal("left partial WAL files")
			}
		})
	}
}
