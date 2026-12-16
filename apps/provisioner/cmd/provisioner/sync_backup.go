package main

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/internal/contracts"
)

func syncBackup(ctx context.Context, id, target, interval, project string) error {
	if project == "" && !contracts.ValidBackupID(id) {
		return contracts.ErrBackupInvalid
	}
	var delay time.Duration
	if interval != "" {
		d, err := time.ParseDuration(interval)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			return contracts.ErrBackupInvalid
		}
		delay = d
	}
	repo, err := backupRepository()
	if err != nil || repo == nil {
		return dbbackup.ErrStorage
	}
	out := json.NewEncoder(os.Stdout)
	return repeatSync(ctx, target, delay, func(ctx context.Context, original os.FileInfo) error {
		if project != "" {
			reports, err := repo.SyncProject(ctx, project, target, original)
			if err != nil {
				return err
			}
			return out.Encode(reports)
		}
		var evidence dbbackup.SyncEvidence
		var err error
		if original == nil {
			evidence, err = repo.SyncExport(ctx, id, target)
		} else {
			evidence, err = repo.SyncExisting(ctx, id, target, original)
		}
		if err != nil {
			return err
		}
		return out.Encode(evidence)
	})
}

// Scheduled runs require an existing destination. If a mount disappears,
// never bootstrap a replacement repository on the underlying filesystem.
func repeatSync(ctx context.Context, target string, delay time.Duration, run func(context.Context, os.FileInfo) error) error {
	var original os.FileInfo
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if delay != 0 {
			current, err := os.Lstat(target)
			if err != nil || !current.IsDir() || original != nil && !os.SameFile(original, current) {
				return dbbackup.ErrStorage
			}
			original = current
		}
		pass, cancel := context.WithTimeout(ctx, 2*time.Hour)
		err := run(pass, original)
		cancel()
		if err != nil || delay == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}
