package dbbackup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func pruneFixture(t *testing.T) (*Repository, contracts.DatabaseBackup, string, string) {
	t.Helper()
	r, _, base := walRepository(t)
	req := base.DatabaseBackupRequest
	req.BackupID = "old"
	old, err := r.Create(t.Context(), req, "", base.TemplateSHA256, false)
	if err != nil {
		t.Fatal(err)
	}
	old.CreatedAt = time.Now().UTC().AddDate(0, 0, -60)
	dir := filepath.Join(r.root, old.BackupID)
	if os.Remove(filepath.Join(dir, manifest)) != nil || writeManifest(dir, r.keys, old) != nil {
		t.Fatal("fixture")
	}
	review, err := r.ReviewRetention(t.Context(), base.ProjectID, 1, 30)
	if err != nil || len(review.Records) != 2 || review.Records[0].PruneConfirmation != "" || len(review.Records[1].PruneConfirmation) != 64 {
		t.Fatal(review, err)
	}
	dest := newExportTarget(t)
	if _, err := r.Export(t.Context(), old.BackupID, dest); err != nil {
		t.Fatal(err)
	}
	return r, old, dest, review.Records[1].PruneConfirmation
}

func TestPruneBackupRequiresCurrentPolicyAndIndependentCopy(t *testing.T) {
	r, b, dest, token := pruneFixture(t)
	ctx := t.Context()
	prune := func(target, confirm string, keep int) error {
		_, err := r.PruneBackup(ctx, b.ProjectID, b.BackupID, target, confirm, keep, 30)
		return err
	}
	if prune(dest, strings.Repeat("0", 64), 1) == nil || prune(dest, token, 2) == nil || prune(r.root, token, 1) == nil {
		t.Fatal("accepted mismatched approval")
	}
	unknown := filepath.Join(r.root, b.BackupID, "other")
	if os.WriteFile(unknown, []byte("unrelated"), 0600) != nil || prune(dest, token, 1) == nil || os.Remove(unknown) != nil {
		t.Fatal("unexpected files")
	}
	copyPath := filepath.Join(dest, b.BackupID, artifact)
	if os.WriteFile(copyPath, []byte("bad"), 0600) != nil || prune(dest, token, 1) == nil {
		t.Fatal("damaged copy accepted")
	}
	if _, err := r.Verify(ctx, b.BackupID, false); err != nil {
		t.Fatal("lost source", err)
	}
}
func TestPruneBackupResumeAndNeverRecapture(t *testing.T) {
	for _, interrupted := range []bool{true, false} {
		r, b, dest, token := pruneFixture(t)
		ctx := t.Context()
		if interrupted && publishPoint(filepath.Join(r.root, b.BackupID), filepath.Join(r.root, prunedPrefix+b.BackupID)) != nil {
			t.Fatal("rename")
		}
		for _, want := range []int64{b.Bytes, 0} {
			got, err := r.PruneBackup(ctx, b.ProjectID, b.BackupID, dest, token, 1, 30)
			if err != nil || got.ReleasedBytes != want {
				t.Fatal(got, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(r.root, b.BackupID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("still published")
		}
		if _, err := r.Create(ctx, b.DatabaseBackupRequest, "", b.TemplateSHA256, false); err == nil {
			t.Fatal("recaptured retired backup")
		}
		mirror := &Repository{root: dest, keys: r.keys, engine: r.engine}
		if _, err := mirror.Verify(ctx, b.BackupID, true); err != nil {
			t.Fatal("lost mirror", err)
		}
	}
}
func TestPruneBackupRejectsNewWALDependency(t *testing.T) {
	r, b, dest, token := pruneFixture(t)
	if _, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "enable"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.PruneBackup(t.Context(), b.ProjectID, b.BackupID, dest, token, 1, 30); err == nil {
		t.Fatal("removed WAL base")
	}
}
