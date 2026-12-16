package dbbackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func newExportTarget(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "copy")
}

func TestBackupExportAuthenticatedWALPrefix(t *testing.T) {
	r, source, b := walRepository(t)
	ctx := t.Context()
	target := newExportTarget(t)
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "enable"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Export(ctx, b.BackupID, target); !errors.Is(err, ErrWALGap) {
		t.Fatalf("published empty chain: %v", err)
	}
	source.closed = 5
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "sync"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.root, b.BackupID, "ignored.key"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := r.Export(ctx, b.BackupID, target)
	if err != nil || report.Segments != 2 || report.ArchivedEndLSN != "0/5000000" || report.Backup != b {
		t.Fatalf("bad snapshot: %+v %v", report, err)
	}
	if _, err := r.Export(ctx, b.BackupID, target); err == nil {
		t.Fatal("overwrote snapshot")
	}
	for _, path := range []string{keyProof, walPrefix + b.ProjectID, filepath.Join(b.BackupID, "ignored.key")} {
		if _, err := os.Lstat(filepath.Join(target, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("extra data in snapshot")
		}
	}
	source.closed = 6
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "sync"); err != nil {
		t.Fatal(err)
	}
	if os.Remove(filepath.Join(r.walDir(b), walName(3, 4)+".enc")) != nil {
		t.Fatal("remove segment")
	}
	missing := newExportTarget(t)
	if _, err := r.Export(ctx, b.BackupID, missing); !errors.Is(err, ErrWALGap) {
		t.Fatalf("accepted a missing segment: %v", err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published damaged snapshot")
	}
	offline := &Repository{root: target, keys: r.keys, engine: r.engine}
	result, err := offline.VerifyWAL(ctx, b.BackupID, nil)
	if err != nil || result.Segments != 2 || result.ArchivedEndLSN != report.ArchivedEndLSN {
		t.Fatal("copy not independent")
	}
}

func TestBackupExportRejectsTamperAndCancellation(t *testing.T) {
	f := newPointFixture(t)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	r := f.repo
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	target := newExportTarget(t)
	if _, err := r.Export(ctx, b.BackupID, target); !errors.Is(err, context.Canceled) {
		t.Fatalf("not cancelled %v", err)
	}
	if _, err := r.Export(t.Context(), b.BackupID, filepath.Join(r.root, "next")); err == nil {
		t.Fatal("accepted nested target")
	}
	point := filepath.Join(r.root, b.BackupID, pointArtifact)
	raw, err := os.ReadFile(point)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err := os.WriteFile(point, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Export(t.Context(), b.BackupID, target); err == nil {
		t.Fatal("exported corrupt point")
	}
	if os.Rename(point, point+".saved") != nil || os.Symlink(point+".saved", point) != nil {
		t.Fatal("fixture")
	}
	if _, err := r.Export(t.Context(), b.BackupID, target); err == nil {
		t.Fatal("followed a symlink")
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil || len(entries) != 0 {
		t.Fatal("incomplete copy left behind")
	}
}
