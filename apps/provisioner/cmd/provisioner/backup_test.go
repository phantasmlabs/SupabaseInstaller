package main

import (
	"errors"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestRestorePointOfflineFlags(t *testing.T) {
	for _, key := range []string{"PROJECT_ROOT", "MANAGER_TOKEN", "PROVISIONER_MODE", "PROVISIONER_TOKEN", "DATABASE_BACKUP_KEY_FILE", "DATABASE_BACKUP_ROOT"} {
		t.Setenv(key, "")
	}
	for _, args := range [][]string{
		{"review-retention", "--project-id", "id", "--keep", "1", "--min-age-days", "-1"},
		{"review-retention", "--project-id", "id", "--keep", "1", "--keep", "2", "--min-age-days", "7"},
		{"review-retention", "--project-id", "id", "--keep", "1", "--min-age-days", "7", "--delete"},
		{"export-backup", "--id", "abc", "--target", "../existing"},
		{"restore-point", "--target", "relative", "--id", "abc"},
		{"restore-database", "--target", "/tmp/new", "--id", "abc", "--target-time", "2026-01-01T00:00:00Z", "--target-lsn", "0/1"},
		{"restore-database", "--target", "/tmp/new", "--id", "abc", "--target-lsn", "0/1", "--target-lsn", "0/2"},
		{"restore-database", "--target", "/tmp/new", "--id", "abc", "--volume", "live"},
		{"restore-point", "--target", "/tmp/new", "--id", "abc", "--target-lsn", "0/1"},
		{"restore-point", "--target", "/", "--id", "abc"},
		{"restore-point", "--target", "/tmp/foo", "--target", "/tmp/bar", "--id", "abc"},
		{"restore-point", "--target", "/tmp/foo", "--id", "abc", "--id", "def"},
		{"restore-point", "--target", "/tmp/foo", "--id", "abc", "--volume", "old"},
		{"restore-point", "--target", "/tmp/foo", "--id", "abc", "positional"},
		{"recovery-db", "--target", "/tmp/foo", "--action", "delete"},
		{"recovery-db", "--target", "/tmp/foo", "--action", "start", "--action", "stop"},
		{"recovery-db", "--target", "/tmp/foo", "--action", "start", "--id", "abc"},
	} {
		if err := offlineRecovery(args[0], args[1:]); !errors.Is(err, contracts.ErrBackupInvalid) {
			t.Fatalf("accepted %v: %v", args, err)
		}
	}
	for _, key := range []string{"PROJECT_ROOT", "MANAGER_TOKEN", "PROVISIONER_MODE", "PROVISIONER_TOKEN"} {
		t.Setenv(key, "active")
		if err := offlineRecovery("restore-point", []string{"--id", "abc", "--target", "/tmp/foo"}); !errors.Is(err, contracts.ErrBackupInvalid) {
			t.Fatalf("service environment %s: %v", key, err)
		}
		t.Setenv(key, "")
	}
}

func TestLocalPointExtractionRequiresOfflineDrill(t *testing.T) {
	t.Setenv("PROJECT_ROOT", "")
	t.Setenv("PROVISIONER_MODE", "")
	for _, args := range [][]string{
		{"--check-identity"},
		{"--drill", "--check-identity", "--wal"},
		{"--drill", "--check-identity", "--target-time", "2026-12-13T00:00:00Z"},
		{"--drill", "--check-identity", "--target-lsn", "0/3000028"},
		{"--extract-assets", "/tmp/point"},
		{"--drill", "--extract-assets="},
		{"--drill", "--extract-assets", "/tmp/one", "--extract-assets", "/tmp/two"},
		{"--drill", "--wal", "--extract-assets", "/tmp/point"},
		{"--drill", "--target-lsn", "0/3000028", "--extract-assets", "/tmp/point"},
		{"--drill", "--target-time", "2026-12-13T00:00:00Z", "--extract-assets", "/tmp/point"},
	} {
		if err := verifyBackup(append([]string{"--id", "sample"}, args...)); !errors.Is(err, contracts.ErrBackupInvalid) {
			t.Fatalf("invalid extraction arguments %v: %v", args, err)
		}
	}
	for _, name := range []string{"PROJECT_ROOT", "PROVISIONER_MODE"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "in-service")
			if err := verifyBackup([]string{"--id", "sample", "--drill", "--check-identity"}); !errors.Is(err, contracts.ErrBackupInvalid) {
				t.Fatalf("in-service identity check not rejected: %v", err)
			}
			if err := verifyBackup([]string{"--id", "sample", "--drill", "--extract-assets", "/tmp/point"}); !errors.Is(err, contracts.ErrBackupInvalid) {
				t.Fatalf("in-service extraction not rejected: %v", err)
			}
		})
	}
}

func TestWALConflictingRecoveryFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--target-time", "2026-12-13T00:00:00Z"},
		{"--target-lsn", "0/3000028"},
		{"--wal", "--drill"},
		{"--drill", "--target-time="},
		{"--drill", "--target-time=", "--target-lsn", "0/3000028"},
		{"--drill", "--target-lsn", "0/3000028", "--target-time", "2026-12-13T00:00:00Z"},
		{"--drill", "--target-lsn", "0/3000028", "--target-lsn", "0/3000040"},
	} {
		if err := verifyBackup(append([]string{"--id", "sample"}, args...)); !errors.Is(err, contracts.ErrBackupInvalid) {
			t.Fatalf("did not reject %v before opening the repository: %v", args, err)
		}
	}
}

func TestCompareObjectsOffline(t *testing.T) {
	for _, k := range []string{"PROJECT_ROOT", "MANAGER_TOKEN", "PROVISIONER_MODE", "PROVISIONER_TOKEN", "DATABASE_BACKUP_ROOT", "DATABASE_BACKUP_KEY_FILE"} {
		t.Setenv(k, "")
	}
	for _, args := range [][]string{{"--from", "a"}, {"--to", "b"}, {"--from", "a", "--to", "a"}, {"--from", "a", "--to", "b", "--target", "/x"}, {"--from", "a", "--from", "b", "--to", "c"}} {
		if !errors.Is(offlineRecovery("compare-objects", args), contracts.ErrBackupInvalid) {
			t.Fatal(args)
		}
	}
}

func TestPruneBackupNeedsExplicitIDAndApproval(t *testing.T) {
	for _, key := range []string{"PROJECT_ROOT", "MANAGER_TOKEN", "PROVISIONER_TOKEN", "PROVISIONER_MODE", "DATABASE_BACKUP_ROOT", "DATABASE_BACKUP_KEY_FILE"} {
		t.Setenv(key, "")
	}
	for _, extra := range [][]string{{}, {"--id", "b"}, {"--id", "b", "--confirm", "yes"}, {"--id", "b", "--delete"}} {
		args := []string{"--project-id", "p", "--keep", "1", "--min-age-days", "30", "--target", "/unused"}
		if err := offlineRecovery("prune-backup", append(args, extra...)); err != contracts.ErrBackupInvalid {
			t.Fatal(extra, err)
		}
	}
}
