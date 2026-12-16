package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

func recordDrill(path, id string, target *dbbackup.RecoveryTarget, identity, extract bool, run func(io.Writer) error) error {
	if path == "" {
		return run(os.Stdout)
	}
	if filepath.Clean(path) != path || !filepath.IsAbs(path) {
		return contracts.ErrBackupInvalid
	}
	dir, err := haagentfs.OpenRoot(path)
	if err != nil {
		return dbbackup.ErrStorage
	}
	defer unix.Close(dir)
	var st unix.Stat_t
	if unix.Fstat(dir, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
		return dbbackup.ErrStorage
	}
	root, err := filepath.EvalSymlinks(os.Getenv("DATABASE_BACKUP_ROOT"))
	dest, e := filepath.EvalSymlinks(path)
	if err != nil || e != nil || !filepath.IsAbs(root) || root == dest || strings.HasPrefix(dest, root+"/") || strings.HasPrefix(root, dest+"/") {
		return contracts.ErrBackupInvalid
	}
	// Keep stdout separate from the durable, allowlisted summary.
	var out bytes.Buffer
	start := time.Now()
	result := run(&out)
	summary := map[string]any{"backupId": id, "startedAt": start.UTC(), "elapsedMs": time.Since(start).Milliseconds(), "verified": result == nil, "checkIdentity": identity, "extractAssets": extract}
	if target != nil {
		summary["targeted"] = true
		if result == nil {
			summary["target"] = *target
		}
	}
	if result != nil {
		summary["error"] = recoveryError(result)
	}
	raw, err := json.Marshal(summary)
	if err != nil || haagentfs.PublishFile(dir, dir, rand.Text()+".json", raw) != nil {
		return dbbackup.ErrStorage
	}
	if result != nil {
		return result
	}
	_, err = out.WriteTo(os.Stdout)
	return err
}
