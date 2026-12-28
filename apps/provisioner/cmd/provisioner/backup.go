package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/apps/provisioner/internal/nodeagent"
	"supabase-manager/apps/provisioner/internal/server"
	"supabase-manager/internal/contracts"
)

// Avoid printing file paths, flag values or child process output.
func recoveryError(err error) string {
	switch {
	case errors.Is(err, contracts.ErrBackupInvalid):
		return "invalid arguments, target or receipt"
	case errors.Is(err, dbbackup.ErrBusy):
		return "recovery directory is busy"
	case errors.Is(err, dbbackup.ErrVerification):
		return "archive or isolated database verification failed"
	case errors.Is(err, dbbackup.ErrWALGap):
		return "WAL chain is incomplete or invalid"
	case errors.Is(err, dbbackup.ErrStorage):
		return "check repository, key, permissions and Docker storage"
	default:
		return "operation failed"
	}
}

func offlineRecovery(command string, args []string) error {
	if os.Getenv("PROJECT_ROOT") != "" || os.Getenv("PROVISIONER_MODE") != "" || os.Getenv("MANAGER_TOKEN") != "" || os.Getenv("PROVISIONER_TOKEN") != "" {
		return contracts.ErrBackupInvalid
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var target, id, action, project, keep, days, interval, from, to, confirm string
	var point dbbackup.RecoveryTarget
	once := func(dst *string) func(string) error {
		return func(v string) error {
			if v == "" || *dst != "" {
				return contracts.ErrBackupInvalid
			}
			*dst = v
			return nil
		}
	}
	if command != "review-retention" && command != "compare-objects" {
		flags.Func("target", "Absolute isolated recovery directory", once(&target))
	}
	switch command {
	case "prune-backup":
		flags.Func("id", "One reviewed ordinary database backup", once(&id))
		flags.Func("confirm", "Confirmation from the matching retention review", once(&confirm))
		fallthrough
	case "review-retention":
		flags.Func("project-id", "Local project identifier", once(&project))
		flags.Func("keep", "Minimum ordinary backups per revision", once(&keep))
		flags.Func("min-age-days", "Minimum age for archival review", once(&days))
	case "compare-objects":
		flags.Func("from", "Earlier local point", once(&from))
		flags.Func("to", "Later local point", once(&to))
	case "sync-project":
		flags.Func("project-id", "Project to mirror", once(&project))
		flags.Func("interval", "Delay between verified syncs", once(&interval))
	case "sync-backup":
		flags.Func("id", "Backup to synchronize", once(&id))
		flags.Func("interval", "Delay between successful syncs to an existing repository", once(&interval))
	case "export-backup":
		flags.Func("id", "Backup to verify and copy into a new repository", once(&id))
	case "restore-database":
		flags.Func("id", "Database-only backup to restore into a new volume", once(&id))
		flags.Func("target-time", "Inclusive RFC3339 transaction time", once(&point.Time))
		flags.Func("target-lsn", "Inclusive WAL position", once(&point.LSN))
	case "restore-point":
		flags.Func("id", "Local point to restore into a new volume", once(&id))
	case "recovery-db":
		flags.Func("action", "start, start-drill, status, verify or stop the isolated database", once(&action))
	default:
		return contracts.ErrBackupInvalid
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || command != "review-retention" && command != "compare-objects" && (!filepath.IsAbs(target) || target == "/" || filepath.Clean(target) != target) {
		return contracts.ErrBackupInvalid
	}
	sig, cancelSignal := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancelSignal()
	ctx, cancel := context.WithTimeout(sig, 2*time.Hour)
	defer cancel()
	if command == "compare-objects" {
		if !contracts.ValidBackupID(from) || !contracts.ValidBackupID(to) || from == to {
			return contracts.ErrBackupInvalid
		}
		repo, err := backupRepository()
		if err != nil || repo == nil {
			return dbbackup.ErrStorage
		}
		changes, err := repo.CompareObjects(ctx, from, to)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(changes)
	}
	if command == "prune-backup" || command == "review-retention" {
		count, e1 := strconv.Atoi(keep)
		age, e2 := strconv.Atoi(days)
		if e1 != nil || e2 != nil || count < 1 || age < 1 || !contracts.ValidBackupID(project) || (command == "prune-backup" && (!contracts.ValidBackupID(id) || len(confirm) != 64)) {
			return contracts.ErrBackupInvalid
		}
		repo, err := backupRepository()
		if err != nil || repo == nil {
			return dbbackup.ErrStorage
		}
		if command == "prune-backup" {
			receipt, err := repo.PruneBackup(ctx, project, id, target, confirm, count, age)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(receipt)
		}
		review, err := repo.ReviewRetention(ctx, project, count, age)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(review)
	}
	var status dbbackup.RecoveryStatus
	var err error
	if command == "sync-backup" || command == "sync-project" {
		if command == "sync-project" && !contracts.ValidBackupID(project) {
			return contracts.ErrBackupInvalid
		}
		return syncBackup(sig, id, target, interval, project)
	}
	if command == "restore-database" && point.Time != "" && point.LSN != "" {
		return contracts.ErrBackupInvalid
	}
	if command == "restore-database" || command == "restore-point" || command == "export-backup" {
		if !contracts.ValidBackupID(id) {
			return contracts.ErrBackupInvalid
		}
		repo, openErr := backupRepository()
		if openErr != nil || repo == nil {
			return dbbackup.ErrStorage
		}
		if command == "export-backup" {
			evidence, err := repo.Export(ctx, id, target)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(evidence)
		}
		if command == "restore-database" {
			var at *dbbackup.RecoveryTarget
			if point.Time != "" || point.LSN != "" {
				at = &point
			}
			status, err = repo.RestoreDatabase(ctx, id, target, at)
		} else {
			status, err = repo.RestorePoint(ctx, id, target)
		}
	} else {
		status, err = dbbackup.ManageRecovery(ctx, os.Getenv("DATABASE_BACKUP_KEY_FILE"), target, action)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(status)
}

func backupRepository() (*dbbackup.Repository, error) {
	dir, key := os.Getenv("DATABASE_BACKUP_ROOT"), os.Getenv("DATABASE_BACKUP_KEY_FILE")
	if dir == "" && key == "" {
		return nil, nil
	}
	return dbbackup.Open(dir, key, dbbackup.Docker{})
}

func prepareBackup(args []string) error {
	flags := flag.NewFlagSet("prepare-backup", flag.ContinueOnError)
	slug := flags.String("slug", "", "Project slug")
	project := flags.String("project-id", "", "Required for a runtime Agent")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !contracts.ValidBackupSlug(*slug) || (os.Getenv("PROVISIONER_MODE") == "" && *project != "") || (os.Getenv("PROVISIONER_MODE") != "" && !contracts.ValidBackupID(*project)) {
		return contracts.ErrBackupInvalid
	}
	if repo, err := backupRepository(); err != nil || repo == nil {
		return dbbackup.ErrStorage
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if *project != "" {
		root, node, err := nodeagent.BackupWorkspace()
		if err != nil {
			return err
		}
		return server.PrepareNodeBackup(ctx, root, node, *project, *slug)
	}
	return dbbackup.Prepare(ctx, os.Getenv("PROJECT_ROOT"), *slug)
}

func archiveWAL(args []string) error {
	flags := flag.NewFlagSet("archive-wal", flag.ContinueOnError)
	id := flags.String("id", "", "Verified base backup ID")
	action := flags.String("action", "status", "enable, protect, status, sync, switch, unprotect or disable")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !contracts.ValidBackupID(*id) {
		return contracts.ErrBackupInvalid
	}
	root := os.Getenv("PROJECT_ROOT")
	if os.Getenv("PROVISIONER_MODE") != "" {
		var err error
		root, _, err = nodeagent.BackupWorkspace()
		if err != nil {
			return err
		}
	}
	repo, err := backupRepository()
	if err != nil || repo == nil {
		return dbbackup.ErrStorage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	status, err := repo.ArchiveWAL(ctx, root, *id, *action)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"wal": status})
}

// The offline verifier deliberately does not load a Manager token, project
// workspace, live database address or the original host's encryption key.
func verifyBackup(args []string) error {
	flags := flag.NewFlagSet("verify-backup", flag.ContinueOnError)
	var history string
	flags.Func("history-dir", "Private directory for drill outcomes", func(path string) error {
		if history != "" || path == "" {
			return contracts.ErrBackupInvalid
		}
		history = path
		return nil
	})
	id := flags.String("id", "", "Backup ID")
	drill := flags.Bool("drill", false, "Start a disposable database without network access and test a rolled-back write")
	identity := flags.Bool("check-identity", false, "Match the local point's API signing keys to the isolated PostgreSQL database during a drill")
	installer := flags.Bool("installer-assets", false, "Also require the live Installer asset digest on stdin")
	wal := flags.Bool("wal", false, "Verify the full archived WAL chain without starting a database")
	var extract string
	flags.Func("extract-assets", "Extract decrypted local assets into a new absolute directory during a drill", func(path string) error {
		if path == "" || extract != "" {
			return contracts.ErrBackupInvalid
		}
		extract = path
		return nil
	})
	var target *dbbackup.RecoveryTarget
	flags.Func("target-time", "Inclusive RFC3339 transaction time for an offline recovery drill", func(s string) error {
		if target != nil || s == "" {
			return contracts.ErrBackupInvalid
		}
		target = &dbbackup.RecoveryTarget{Time: s}
		return nil
	})
	flags.Func("target-lsn", "Inclusive WAL position for an offline recovery drill", func(s string) error {
		if target != nil || s == "" {
			return contracts.ErrBackupInvalid
		}
		target = &dbbackup.RecoveryTarget{LSN: s}
		return nil
	})
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !contracts.ValidBackupID(*id) {
		return contracts.ErrBackupInvalid
	}
	if *wal && *drill || target != nil && !*drill || (extract != "" || *identity) && (!*drill || target != nil || os.Getenv("PROJECT_ROOT") != "" || os.Getenv("PROVISIONER_MODE") != "") {
		return contracts.ErrBackupInvalid
	}
	if history != "" && !*drill || *installer && (!*identity || history != "" || extract != "") {
		return contracts.ErrBackupInvalid
	}
	return recordDrill(history, *id, target, *identity, extract != "", func(out io.Writer) error {
		repo, err := backupRepository()
		if err != nil || repo == nil {
			return dbbackup.ErrStorage
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		defer cancel()
		start := time.Now()
		if target != nil || *wal {
			result, err := repo.VerifyWAL(ctx, *id, target)
			if err != nil {
				return err
			}
			return json.NewEncoder(out).Encode(struct {
				dbbackup.WALVerification
				Verified  bool  `json:"verified"`
				Drill     bool  `json:"drill"`
				ElapsedMS int64 `json:"elapsedMs"`
			}{result, true, *drill, time.Since(start).Milliseconds()})
		}
		if *identity {
			var result contracts.DatabaseBackup
			var evidence dbbackup.IdentityEvidence
			if *installer {
				data, e := io.ReadAll(io.LimitReader(os.Stdin, 65))
				if e != nil || len(data) != 64 {
					return contracts.ErrBackupInvalid
				}
				result, evidence, err = repo.VerifyInstallerPoint(ctx, *id, string(data))
			} else {
				result, evidence, err = repo.VerifyPointIdentity(ctx, *id, extract)
			}
			if err != nil {
				return err
			}
			return json.NewEncoder(out).Encode(map[string]any{"verified": true, "drill": true, "assetsExtracted": extract != "", "identity": evidence, "elapsedMs": time.Since(start).Milliseconds(), "backup": result})
		}
		if extract != "" {
			result, err := repo.ExtractPoint(ctx, *id, extract)
			if err != nil {
				return err
			}
			return json.NewEncoder(out).Encode(map[string]any{"verified": true, "drill": true, "assetsExtracted": true, "elapsedMs": time.Since(start).Milliseconds(), "backup": result})
		}
		result, err := repo.Verify(ctx, *id, *drill)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]any{"verified": true, "drill": *drill || result.Scope == contracts.BackupScopeLocal, "elapsedMs": time.Since(start).Milliseconds(), "backup": result})
	})
}

func checkLiveObjects(args []string) error {
	if len(args) != 2 || args[0] != "--id" || !contracts.ValidBackupID(args[1]) || os.Getenv("PROVISIONER_MODE") != "" || os.Getenv("PROVISIONER_TOKEN") != "" || os.Getenv("MANAGER_TOKEN") != "" {
		return contracts.ErrBackupInvalid
	}
	repo, err := backupRepository()
	if err != nil || repo == nil {
		return dbbackup.ErrStorage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	result, err := repo.CheckLiveObjects(ctx, os.Getenv("PROJECT_ROOT"), args[1])
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
