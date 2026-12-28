package dbbackup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

var ErrHistoryRequired = errors.New("verified deployment history required")

type IdentityRunner interface {
	MigrateBackupIdentity(context.Context, string, string, string, string, string) (string, error)
}

// MigrateLiveIdentity is only for a Manager-authenticated, live local project.
// The caller owns the workspace lock. Keep the metadata fence through the SQL
// commit and publication. A crash between them can only adopt an exact match.
func MigrateLiveIdentity(ctx context.Context, fs *projectfs.Root, runner IdentityRunner, req contracts.BackupIdentityMigration) error {
	if !req.Valid() || fs.CheckReconcileProjectPath(req.Slug) != nil {
		return ErrVerification
	}
	unchanged := errors.New("already verified")
	_, err := fs.WithProjectMetadataLock(req.Slug, func(meta *projectfs.Metadata) error {
		if meta.Slug != req.Slug || meta.ProjectID != req.ProjectID {
			return ErrVerification
		}
		repair := meta.Rotation != nil || meta.Revision != req.Revision
		if meta.Rotation != nil && meta.Rotation.Phase != "db-rotated" {
			// Active operations are fenced by Manager admission and the workspace lock.
			// An orphan in an ambiguous phase requires intervention.
			return ErrVerification
		}
		if meta.Revision <= 0 || meta.Revision > req.Revision || meta.Configuration.Revision != meta.Revision || !meta.Configuration.Services.Database || (!repair && req.History != nil) {
			return ErrVerification
		}
		if repair {
			// Never enroll an unbound database while repairing a ledger.
			if meta.BackupSystemID == "" {
				return ErrVerification
			}
			if req.History == nil {
				return ErrHistoryRequired
			}
		}
		dir, err := fs.ProjectPath(req.Slug)
		if err != nil {
			return ErrVerification
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return ErrVerification
		}
		defer root.Close()
		if plainDirectory(root, ".manager-runtime") != nil {
			return ErrVerification
		}
		target, err := root.Readlink(".manager-runtime/current")
		generation, ok := strings.CutPrefix(target, "generations/")
		if err != nil || !ok || !generationName.MatchString(generation) {
			return ErrVerification
		}
		env := pointFile{Path: runtimePrefix + generation + "/.env"}
		check := newPointCheck()
		if check.scanFile(ctx, root, &env, nil) != nil {
			return ErrVerification
		}
		keys, err := verifiedRuntimeKeys(check.private[env.Path], true)
		if err != nil {
			return ErrVerification
		}
		want := contracts.NewBackupIdentityMigration(req.ProjectID, req.Slug, req.Revision, keys)
		if !hmac.Equal([]byte(want.Proof), []byte(req.Proof)) {
			return ErrVerification
		}
		files := []pointFile{env}
		original := pointFile{Path: "project.json"}
		if repair {
			if check.scanFile(ctx, root, &original, nil) != nil {
				return ErrVerification
			}
			files = append(files, original)
			functions := pointFile{Path: env.Path + ".functions"}
			if check.scanFile(ctx, root, &functions, nil) != nil || !matchesHistory(req, meta, generation, keys.JWTSecret, check.private[functions.Path]) {
				return ErrVerification
			}
			files = append(files, functions)
		}
		id, _, err := liveDatabaseContainer(ctx, dir, req.Slug)
		if err != nil {
			return err
		}
		// Compare the running container's bootstrap credential without inspecting
		// or returning its environment. No password enters a Docker argument.
		nonce := randomSuffix()
		digest := sha256.Sum256([]byte(nonce + ":" + keys.DatabasePassword))
		reply, err := output(ctx, "exec", id, "/bin/sh", "-ec", `pg_isready -q -U supabase_admin -d postgres && printf '%s:%s' "$1" "${POSTGRES_PASSWORD:?}" | sha256sum`, "check", nonce)
		if err != nil {
			return ErrSource
		}
		if !hmac.Equal([]byte(reply), []byte(hex.EncodeToString(digest[:])+"  -")) {
			return ErrVerification
		}
		if repair {
			// A stale bootstrap environment alone cannot prove a rollback.
			got, e := output(ctx, "exec", id, "/bin/sh", "-ec", `PGCONNECT_TIMEOUT=4 PGPASSWORD="$POSTGRES_PASSWORD" psql -XAtqw -h 127.0.0.1 -U supabase_admin -d postgres -c 'SELECT system_identifier FROM pg_catalog.pg_control_system()'`)
			if e != nil || got != meta.BackupSystemID {
				return ErrVerification
			}
		}
		stable := func() bool {
			for _, file := range files {
				again := pointFile{Path: file.Path}
				if newPointCheck().scanFile(ctx, root, &again, nil) != nil || again.SHA256 != file.SHA256 {
					return false
				}
			}
			current, e := root.Readlink(".manager-runtime/current")
			return e == nil && current == target
		}
		if !stable() {
			return ErrVerification
		}
		system, err := runner.MigrateBackupIdentity(ctx, id, req.Slug, req.ProjectID, keys.JWTSecret, meta.BackupSystemID)
		if err != nil || system == "" || meta.BackupSystemID != "" && meta.BackupSystemID != system {
			return ErrVerification
		}
		if repair {
			after, _, e := liveDatabaseContainer(ctx, dir, req.Slug)
			if ctx.Err() != nil || e != nil || after != id || !stable() {
				return ErrVerification
			}
			if !archiveHistory(root, meta, original.SHA256) || ctx.Err() != nil || !stable() {
				return ErrVerification
			}
			meta.Revision = req.Revision
			meta.Configuration.Revision = req.Revision
			meta.Rotation = nil
			return nil
		}
		if meta.BackupSystemID == system {
			return unchanged
		}
		meta.BackupSystemID = system
		return nil
	})
	if errors.Is(err, unchanged) {
		return nil
	}
	return err
}

// An older counter is only attributable to the Manager's successful apply
// when the exact same operation was acknowledged at the selected revision.
func matchesHistory(req contracts.BackupIdentityMigration, meta *projectfs.Metadata, generation, secret string, functions []byte) bool {
	h := req.History
	if h == nil || h.Proof == "" || !hmac.Equal([]byte(h.Proof), []byte(h.Sign(req, meta.Configuration, functions, secret))) {
		return false
	}
	var ack contracts.ReconcileProjectResponse
	if json.Unmarshal(meta.Idempotency[h.Applied], &ack) != nil || ack.OperationID != h.Applied || ack.ProjectID != meta.ProjectID || ack.Revision != meta.Revision ||
		ack.Error != nil || ack.RolledBack || ack.RuntimeOutcomeUnknown || len(ack.EnabledServices) == 0 || !slices.Equal(ack.EnabledServices, meta.EnabledServices) {
		return false
	}
	j := meta.Rotation
	if j == nil {
		return true
	}
	if j.Phase != "db-rotated" || h.Rotation == "" || j.OperationID != h.Rotation || j.NextRevision != h.RotationRevision ||
		j.ExpectedRevision != j.NextRevision-1 || j.NextRevision >= meta.Revision ||
		!generationName.MatchString(j.OldGeneration) || !generationName.MatchString(j.NewGeneration) ||
		j.OldGeneration == j.NewGeneration || generation == j.OldGeneration || generation == j.NewGeneration {
		return false
	}
	var rollback contracts.RotateDatabasePasswordResponse
	return json.Unmarshal(meta.Idempotency[j.OperationID+":rotate"], &rollback) == nil && rollback.OperationID == j.OperationID &&
		rollback.ProjectID == meta.ProjectID && rollback.Revision == j.ExpectedRevision && rollback.RolledBack && rollback.RuntimeChanged && !rollback.RuntimeOutcomeUnknown &&
		rollback.Error != nil && rollback.Error.Code == "ROTATE_DATABASE_PASSWORD_FAILED"
}

// Preserve the exact pre-repair bytes outside the active generation. Refuse
// metadata from a newer schema that would lose fields on publication.
func archiveHistory(root *os.Root, meta *projectfs.Metadata, digest string) bool {
	raw, err := root.ReadFile("project.json")
	sum := sha256.Sum256(raw)
	if err != nil || hex.EncodeToString(sum[:]) != digest {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var before projectfs.Metadata
	if dec.Decode(&before) != nil || !reflect.DeepEqual(before, *meta) {
		return false
	}
	name := ".manager-runtime/pre-identity-" + randomSuffix() + ".json"
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false
	}
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err != nil || closeErr != nil {
		_ = root.Remove(name)
		return false
	}
	dir, err := root.Open(".manager-runtime")
	if err != nil {
		return false
	}
	defer dir.Close()
	return dir.Sync() == nil
}
