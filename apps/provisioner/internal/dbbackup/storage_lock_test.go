package dbbackup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"supabase-manager/internal/contracts"
)

type fakeStorageCoordinator struct {
	*pointTestEngine
	calls      int
	locked     bool
	duration   int64
	releaseErr error
}

func (f *fakeStorageCoordinator) withStorageLock(ctx context.Context, dir string, b *contracts.DatabaseBackup, work func(context.Context) error) (int64, error) {
	f.calls++
	f.locked = true
	defer func() { f.locked = false }()
	if !b.CoordinateStorage || !b.DatabaseBackupRequest.Valid() || filepath.Base(dir) != b.Slug {
		return 0, ErrCoordination
	}
	if err := work(ctx); err != nil {
		return 0, err
	}
	return f.duration, f.releaseErr
}

func (f *fakeStorageCoordinator) verifyCatalog(ctx context.Context, b contracts.DatabaseBackup, r io.Reader, c *pointCatalog) error {
	if f.locked {
		return errors.New("held source lock while verifying")
	}
	return f.pointTestEngine.verifyCatalog(ctx, b, r, c)
}

func TestLocalPointStorageCoordination(t *testing.T) {
	f := newPointFixture(t)
	f.req.CoordinateStorage = true
	if f.repo.SupportsStorageCoordination() {
		t.Fatal("advertised unsupported engine")
	}
	if _, err := f.capture(t); !errors.Is(err, ErrCoordination) || f.engine.captures != 0 {
		t.Fatal("silently downgraded a coordinated request")
	}
	lock := &fakeStorageCoordinator{pointTestEngine: f.engine, duration: 721}
	f.repo.engine = lock
	f.engine.beforeCapture = func() {
		if !lock.locked {
			t.Fatal("database capture outside lock")
		}
	}
	b, err := f.capture(t)
	if err != nil || b.StorageLockMS != 721 || !b.CoordinateStorage || lock.locked || lock.calls != 1 {
		t.Fatalf("invalid coordinated capture: %v", err)
	}
	replayed, err := f.repo.Create(t.Context(), f.req, "", "", true)
	if err != nil || replayed != b || lock.calls != 1 || f.engine.captures != 1 {
		t.Fatal("recovered job re-locked or re-captured its source")
	}
	f.req.CoordinateStorage = false
	if _, err = f.capture(t); err == nil || lock.calls != 1 {
		t.Fatal("matched a point with different coordination")
	}
	f.req.BackupID = "unguarded"
	f.engine.beforeCapture = nil
	if manual, err := f.capture(t); err != nil || manual.StorageLockMS != 0 || lock.calls != 1 {
		t.Fatal("old local request changed")
	}
}

func TestLocalPointIncompleteStorageCoordination(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration int64
		failure  error
	}{
		{"lost", 2, ErrCoordination}, {"missing", 0, nil}, {"excessive", contracts.MaxStorageLockMS + 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPointFixture(t)
			f.req.CoordinateStorage = true
			lock := &fakeStorageCoordinator{pointTestEngine: f.engine, duration: tc.duration, releaseErr: tc.failure}
			f.repo.engine = lock
			if _, err := f.capture(t); !errors.Is(err, ErrCoordination) || lock.locked || f.engine.verifications != 0 {
				t.Fatal("did not stop before verification on incomplete lock evidence")
			}
			if _, err := os.Lstat(filepath.Join(f.repo.root, f.req.BackupID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published uncoordinated data")
			}
		})
	}
}
