package dbbackup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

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
		if meta.Rotation != nil {
			return ErrBusy
		}
		if meta.Revision != req.Revision || meta.Configuration.Revision != req.Revision || !meta.Configuration.Services.Database {
			return ErrVerification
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
		// Re-read after Docker inspection to reject an intervening edit.
		again := pointFile{Path: env.Path}
		if newPointCheck().scanFile(ctx, root, &again, nil) != nil || again.SHA256 != env.SHA256 {
			return ErrVerification
		}
		if current, err := root.Readlink(".manager-runtime/current"); err != nil || current != target {
			return ErrVerification
		}
		system, err := runner.MigrateBackupIdentity(ctx, id, req.Slug, req.ProjectID, keys.JWTSecret, meta.BackupSystemID)
		if err != nil || system == "" || meta.BackupSystemID != "" && meta.BackupSystemID != system {
			return ErrVerification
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
