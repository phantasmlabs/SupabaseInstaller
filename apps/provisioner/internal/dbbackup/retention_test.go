package dbbackup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupRetentionReviewDoesNotMutate(t *testing.T) {
	r, source, base := walRepository(t)
	ctx := t.Context()
	source.closed = 4
	if _, err := r.ArchiveWAL(ctx, "", base.BackupID, "enable"); err != nil {
		t.Fatal(err)
	}
	// Make the age and revision boundaries independent of wall-clock timing.
	makeBase := func(id string, revision int64, age int) {
		req := base.DatabaseBackupRequest
		req.BackupID, req.Revision = id, revision
		b, err := r.Create(ctx, req, "", strings.Repeat("1", 64), false)
		if err != nil {
			t.Fatal(err)
		}
		b.CreatedAt = time.Now().UTC().AddDate(0, 0, -age)
		dir := filepath.Join(r.root, id)
		if os.Remove(filepath.Join(dir, manifest)) != nil || writeManifest(dir, r.keys, b) != nil {
			t.Fatal("age fixture")
		}
	}
	makeBase("oldest", 2, 90)
	makeBase("previous", 2, 9)
	makeBase("latest", 2, 1)
	makeBase("historic", 1, 120)
	review, err := r.ReviewRetention(ctx, base.ProjectID, 1, 30)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{base.BackupID: "hold_active_wal", "oldest": "review_for_export", "previous": "hold_window", "latest": "hold_latest", "historic": "hold_latest"}
	if len(review.Records) != len(want) {
		t.Fatal("missing review records")
	}
	for _, entry := range review.Records {
		if entry.Disposition != want[entry.BackupID] {
			t.Fatalf("unexpected review: %+v", entry)
		}
		if _, err := r.Verify(ctx, entry.BackupID, false); err != nil {
			t.Fatal("review altered an archive")
		}
	}
	if source.captures != 5 {
		t.Fatal("review recaptured database")
	}
	if _, err := r.ReviewRetention(ctx, "different", 1, 1); err == nil {
		t.Fatal("unknown project accepted")
	}
	if _, err := r.ReviewRetention(ctx, base.ProjectID, 0, 1); err == nil {
		t.Fatal("unprotected policy accepted")
	}
	if os.Remove(filepath.Join(r.walDir(base), walName(3, 3)+".enc")) != nil {
		t.Fatal("remove test segment")
	}
	if report, err := r.ReviewRetention(ctx, base.ProjectID, 1, 30); !errors.Is(err, ErrWALGap) || len(report.Records) != 0 {
		t.Fatalf("partial review of broken chain: %v", err)
	}
}

func TestBackupRetentionPointAlwaysHeldAndAudited(t *testing.T) {
	f := newPointFixture(t)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	r := f.repo
	report, err := r.ReviewRetention(t.Context(), b.ProjectID, 1, 1)
	if err != nil || len(report.Records) != 1 || report.Records[0].Disposition != "hold_local_point" {
		t.Fatalf("missing local point: %v", err)
	}
	path := filepath.Join(r.root, b.BackupID, pointArtifact)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	if os.WriteFile(path, data, 0600) != nil {
		t.Fatal("damage fixture")
	}
	if _, err := r.ReviewRetention(t.Context(), b.ProjectID, 1, 1); !errors.Is(err, ErrVerification) {
		t.Fatalf("missed corruption %v", err)
	}
}
