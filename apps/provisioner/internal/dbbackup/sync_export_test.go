package dbbackup

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSyncExportAppendAndResume(t *testing.T) {
	r, source, b := walRepository(t)
	ctx, id, target := t.Context(), b.BackupID, newExportTarget(t)
	first, err := r.SyncExport(ctx, id, target)
	if err != nil || !first.Created || first.Segments != 0 {
		t.Fatalf("create %+v %v", first, err)
	}
	stat := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	original := stat(target)
	archive := func(action string) {
		t.Helper()
		if _, err := r.ArchiveWAL(ctx, "", id, action); err != nil {
			t.Fatal(err)
		}
	}
	syncCopy := func(total, copied uint64) {
		t.Helper()
		got, err := r.SyncExisting(ctx, id, target, original)
		if err != nil || got.Created || got.Segments != total || got.CopiedSegments != copied {
			t.Fatalf("sync %+v %v", got, err)
		}
	}
	syncCopy(0, 0)
	archive("enable")
	source.closed = 5
	archive("sync")
	syncCopy(2, 2)
	dest := &Repository{root: target, keys: r.keys, engine: r.engine}
	dir := dest.walDir(b)
	path := filepath.Join(dir, walHead)
	prev := stat(path)
	syncCopy(2, 0)
	if !os.SameFile(prev, stat(path)) {
		t.Fatal("rewrote unchanged head")
	}
	source.closed = 7
	archive("sync")
	// A crash left one authentic file beyond the committed prefix.
	name := walName(3, 5) + ".enc"
	pending := filepath.Join(dir, name)
	if err := copyPrivate(ctx, filepath.Join(r.walDir(b), name), pending, -2*segmentSize); err != nil {
		t.Fatal(err)
	}
	before := stat(pending)
	syncCopy(4, 1)
	if !os.SameFile(before, stat(pending)) {
		t.Fatal("replaced staged segment")
	}
	result, err := dest.VerifyWAL(ctx, id, nil)
	if err != nil || result.Segments != 4 {
		t.Fatalf("offline verification %+v %v", result, err)
	}
}

func TestSyncExportRejectsDamage(t *testing.T) {
	r, source, b := walRepository(t)
	ctx, id, target := t.Context(), b.BackupID, newExportTarget(t)
	if _, err := r.ArchiveWAL(ctx, "", id, "enable"); err != nil {
		t.Fatal(err)
	}
	source.closed = 4
	if _, err := r.ArchiveWAL(ctx, "", id, "sync"); err != nil {
		t.Fatal(err)
	}
	first, err := r.SyncExport(ctx, id, target)
	if err != nil || first.CopiedSegments != 1 {
		t.Fatalf("first %+v %v", first, err)
	}
	source.closed = 6
	if _, err := r.ArchiveWAL(ctx, "", id, "sync"); err != nil {
		t.Fatal(err)
	}
	dest := &Repository{root: target, keys: r.keys, engine: r.engine}
	pending := filepath.Join(dest.walDir(b), walName(3, 4)+".enc")
	bad := filepath.Join(r.walDir(b), walName(3, 5)+".enc")
	if err := os.WriteFile(bad, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncExport(ctx, id, target); err == nil {
		t.Fatal("accepted damaged source")
	}
	if _, err := os.Lstat(pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published partial delta")
	}
	if err := os.WriteFile(pending, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncExport(ctx, id, target); err == nil {
		t.Fatal("accepted foreign segment")
	}
	if data, err := os.ReadFile(pending); err != nil || string(data) != "foreign" {
		t.Fatal("overwrote foreign segment")
	}
	if got, err := dest.VerifyWAL(ctx, id, nil); err != nil || got.Segments != 1 {
		t.Fatal("lost prior valid head", err)
	}
}

func TestSyncExportPointMountIdentity(t *testing.T) {
	f := newPointFixture(t)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	ctx, r, id, target := t.Context(), f.repo, b.BackupID, newExportTarget(t)
	if _, err := r.SyncExport(ctx, id, target); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncExisting(ctx, id, target, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(target, target+".saved"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncExisting(ctx, id, target, original); err == nil {
		t.Fatal("recreated missing mount")
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created local export")
	}
	if _, err := r.SyncExport(ctx, id, target); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncExisting(ctx, id, target, original); err == nil {
		t.Fatal("accepted replaced mount")
	}
	lock, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncExport(ctx, id, target); !errors.Is(err, ErrBusy) {
		t.Fatalf("concurrent writer: %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, id, pointArtifact), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncExport(ctx, id, target); err == nil {
		t.Fatal("accepted damaged destination")
	}
}
