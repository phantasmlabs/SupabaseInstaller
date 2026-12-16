package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/internal/contracts"
)

func TestSyncBackupBoundaries(t *testing.T) {
	for _, k := range []string{"PROJECT_ROOT", "PROVISIONER_MODE", "MANAGER_TOKEN", "PROVISIONER_TOKEN", "DATABASE_BACKUP_ROOT", "DATABASE_BACKUP_KEY_FILE"} {
		t.Setenv(k, "")
	}
	for _, args := range [][]string{
		{"--target", "relative", "--id", "a"}, {"--target", "/", "--id", "a"}, {"--target", "/unused", "--id", "../a"},
		{"--target", "/unused", "--id", "a", "--interval", "3s"}, {"--target", "/unused", "--id", "a", "--interval", "25h"},
		{"--target", "/unused", "--id", "a", "--interval", "1h", "--interval", "1m"}, {"--target", "/unused", "--id", "a", "--delete"},
	} {
		if err := offlineRecovery("sync-backup", args); !errors.Is(err, contracts.ErrBackupInvalid) {
			t.Fatal(args, err)
		}
	}
	t.Setenv("PROVISIONER_TOKEN", "active")
	if err := offlineRecovery("sync-backup", []string{"--target", "/unused", "--id", "a"}); !errors.Is(err, contracts.ErrBackupInvalid) {
		t.Fatal(err)
	}
}

func TestRepeatSyncProtectsDestination(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "repository")
	never := func(context.Context, os.FileInfo) error { t.Fatal("untrusted target"); return nil }
	if err := repeatSync(t.Context(), path, time.Millisecond, never); !errors.Is(err, dbbackup.ErrStorage) {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := repeatSync(t.Context(), path, time.Millisecond, func(ctx context.Context, _ os.FileInfo) error {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded sync")
		}
		if calls == 2 {
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			return os.Mkdir(path, 0700)
		}
		if calls > 2 {
			t.Fatal("used replacement directory")
		}
		return nil
	})
	if calls != 2 || !errors.Is(err, dbbackup.ErrStorage) {
		t.Fatal(calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	if err := repeatSync(ctx, path, time.Hour, func(context.Context, os.FileInfo) error { cancel(); return nil }); err != nil {
		t.Fatal(err)
	}
}
