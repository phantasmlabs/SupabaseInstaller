package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"sync"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/internal/contracts"
)

type backupBackend interface {
	DatabaseBackup(context.Context, *dbbackup.Repository, contracts.DatabaseBackupRequest, bool) (contracts.DatabaseBackup, error)
}

// Agent requests have already acquired the installed project claim.
func registerBackups(mux *http.ServeMux, options Options) {
	backend, ok := options.Backend.(backupBackend)
	enabled := ok && options.Backups != nil
	const root = "/var/lib/supabase-recovered/"
	var restoring sync.Mutex
	canRestore := enabled && os.Getenv("DATABASE_RECOVERY_ENABLED") == "1"
	mux.HandleFunc("POST /internal/v1/backups/restore-copy", func(w http.ResponseWriter, r *http.Request) {
		var req contracts.DatabaseBackupRequest
		if !canRestore || claimFrom(r) != nil || decodeJSON(w, r, &req) != nil || !req.Valid() {
			writeError(w, 400, "INVALID_REQUEST", "Invalid recovery request")
			return
		}
		if !restoring.TryLock() {
			writeError(w, 409, "BACKUP_BUSY", "A restore is active")
			return
		}
		defer restoring.Unlock()
		b, err := options.Backups.Verify(r.Context(), req.BackupID, false)
		if err != nil || b.Validate(req) != nil {
			writeError(w, 409, "BACKUP_INVALID", "Backup verification failed")
			return
		}
		var nonce [16]byte
		rand.Read(nonce[:])
		name := hex.EncodeToString(nonce[:])
		if req.Scope == contracts.BackupScopeLocal {
			_, err = options.Backups.RestorePoint(r.Context(), req.BackupID, root+name)
		} else {
			_, err = options.Backups.RestoreDatabase(r.Context(), req.BackupID, root+name, nil)
		}
		if err != nil {
			writeError(w, 409, "BACKUP_INVALID", "Restore failed")
			return
		}
		writeJSON(w, 200, map[string]string{"copy": name})
	})
	mux.HandleFunc("GET /internal/v1/backups", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"restoreCopy": canRestore, "enabled": enabled, "localPoints": enabled, "storageCoordination": enabled && options.Backups.SupportsStorageCoordination()})
	})
	mux.HandleFunc("GET /internal/v1/backups/wal/{projectID}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !enabled {
			writeError(w, 503, "BACKUP_DISABLED", "Database backup repository is disabled")
			return
		}
		projectID := r.PathValue("projectID")
		if !contracts.ValidBackupID(projectID) {
			writeError(w, 400, "INVALID_REQUEST", "Invalid project identity")
			return
		}
		status, err := options.Backups.WALStatus(projectID)
		if err != nil {
			writeError(w, 503, "BACKUP_STORAGE", "WAL status unavailable")
			return
		}
		if c := claimFrom(r); c != nil && status != nil {
			if projectID != c.owner.Project || status.Validate(projectID, c.physical) != nil {
				denyProject(w)
				return
			}
			status.Slug = c.owner.Slug
		}
		writeJSON(w, 200, map[string]any{"wal": status})
	})
	run := func(recoverOnly bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !enabled {
				writeError(w, 503, "BACKUP_DISABLED", "Database backup repository is disabled")
				return
			}
			var req contracts.DatabaseBackupRequest
			if decodeJSON(w, r, &req) != nil || !req.Valid() {
				writeError(w, 400, "INVALID_REQUEST", "Invalid database backup")
				return
			}
			claim := claimFrom(r)
			if claim != nil {
				if req.ProjectID != claim.owner.Project || req.Slug != claim.owner.Slug || req.Revision != claim.metadata.Revision {
					denyProject(w)
					return
				}
				req.Slug = claim.physical
			}
			b, err := backend.DatabaseBackup(r.Context(), options.Backups, req, recoverOnly)
			switch {
			case errors.Is(err, dbbackup.ErrCoordination):
				writeError(w, 422, "BACKUP_COORDINATION", "Storage metadata coordination failed")
			case errors.Is(err, dbbackup.ErrPointChanged), errors.Is(err, dbbackup.ErrPointCatalog):
				writeError(w, 422, "BACKUP_INVALID", "Local recovery point is incomplete or changed during capture")
			case errors.Is(err, dbbackup.ErrBusy):
				writeError(w, 409, "BACKUP_BUSY", "Backup in progress")
			case errors.Is(err, dbbackup.ErrSource):
				writeError(w, 409, "BACKUP_SOURCE", "Source database unavailable")
			case errors.Is(err, dbbackup.ErrReplication):
				writeError(w, 422, "BACKUP_REPLICATION", "Unable to capture PostgreSQL base backup")
			case errors.Is(err, dbbackup.ErrVerification), errors.Is(err, contracts.ErrBackupInvalid):
				writeError(w, 422, "BACKUP_INVALID", "Database backup verification failed")
			case err != nil:
				writeError(w, 503, "BACKUP_STORAGE", "No verified backup could be stored or recovered")
			default:
				if claim != nil {
					if b.Validate(req) != nil {
						denyProject(w)
						return
					}
					b.Slug = claim.owner.Slug
				}
				writeJSON(w, 200, b)
			}
		}
	}
	mux.HandleFunc("POST /internal/v1/backups", run(false))
	mux.HandleFunc("POST /internal/v1/backups/check", run(true))
}

// Node requests arrive only after the installed owner is locked and verified.
func migrateBackupIdentity(options Options) http.HandlerFunc {
	backend, ok := options.Backend.(interface {
		MigrateBackupIdentity(context.Context, contracts.BackupIdentityMigration) error
	})
	return func(w http.ResponseWriter, r *http.Request) {
		var input contracts.BackupIdentityMigration
		if !ok || decodeJSONLimit(w, r, &input, 2048) != nil || !input.Valid() {
			writeError(w, 400, "INVALID_REQUEST", "Invalid identity migration")
			return
		}
		logical := input.Slug
		if c := claimFrom(r); c != nil {
			if c.install || input.ProjectID != c.owner.Project || input.Slug != c.owner.Slug || input.Revision != c.metadata.Revision {
				denyProject(w)
				return
			}
			input.Slug = c.physical
		}
		err := backend.MigrateBackupIdentity(r.Context(), input)
		switch {
		case errors.Is(err, dbbackup.ErrHistoryRequired):
			writeError(w, 412, "IDENTITY_HISTORY_REQUIRED", "Verified deployment history required")
		case errors.Is(err, dbbackup.ErrBusy), errors.Is(err, dbbackup.ErrSource):
			writeError(w, 503, "BACKUP_BUSY", "Live database unavailable")
		case err != nil:
			writeError(w, 409, "BACKUP_IDENTITY_CONFLICT", "Database identity could not be verified")
		default:
			writeJSON(w, 200, map[string]any{"projectId": input.ProjectID, "slug": logical, "revision": input.Revision, "verified": true})
		}
	}
}
