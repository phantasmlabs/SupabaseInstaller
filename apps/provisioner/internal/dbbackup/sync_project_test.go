package dbbackup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncProjectTracksNewBasesAndWAL(t *testing.T) {
	r, source, b := walRepository(t)
	ctx := t.Context()
	target := filepath.Join(newExportTarget(t), b.ProjectID)
	if _, err := r.SyncProject(ctx, b.ProjectID, target, nil); err == nil {
		t.Fatal("created missing mount")
	}
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.SyncProject(ctx, b.ProjectID, target, original)
	if err != nil || len(first) != 1 || !first[0].Created {
		t.Fatal(first, err)
	}
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "enable"); err != nil {
		t.Fatal(err)
	}
	source.closed = 5
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "sync"); err != nil {
		t.Fatal(err)
	}
	req := b.DatabaseBackupRequest
	req.BackupID = "newbase"
	if _, err := r.Create(ctx, req, "", b.TemplateSHA256, false); err != nil {
		t.Fatal(err)
	}
	req.BackupID = "otherbase"
	req.ProjectID = "different"
	if _, err := r.Create(ctx, req, "", b.TemplateSHA256, false); err != nil {
		t.Fatal(err)
	}
	next, err := r.SyncProject(ctx, b.ProjectID, target, original)
	if err != nil || len(next) != 2 {
		t.Fatal(next, err)
	}
	for _, pass := range next {
		if pass.Backup.ProjectID != b.ProjectID || (pass.Backup.BackupID == b.BackupID && (pass.Created || pass.CopiedSegments != 2)) || (pass.Backup.BackupID == "newbase" && !pass.Created) {
			t.Fatal(pass)
		}
	}
	if err := os.Rename(target, target+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SyncProject(ctx, b.ProjectID, target, original); err == nil {
		t.Fatal("accepted replacement mount")
	}
}
