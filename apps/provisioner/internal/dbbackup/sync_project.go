package dbbackup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
)

// SyncProject follows newly published bases and local points without requiring
// a backup ID change in the scheduler. Each child is an independent repository.
// Never delete old exports or create the mounted project directory.
func (r *Repository) SyncProject(ctx context.Context, project, target string, original os.FileInfo) ([]SyncEvidence, error) {
	if !contracts.ValidBackupID(project) || !canonicalTarget(target) || filepath.Base(target) != project {
		return nil, errInvalid
	}
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil || root == target || strings.HasPrefix(root, target+"/") || strings.HasPrefix(target, root+"/") {
		return nil, errInvalid
	}
	if real, err := filepath.EvalSymlinks(target); err != nil || real != target || checkedDir(target, false) != nil {
		return nil, ErrStorage
	}
	lock, err := os.OpenFile(target, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, ErrStorage
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, ErrBusy
	}
	info, err := lock.Stat()
	if err != nil || info.Mode().Perm() != 0700 || (original != nil && !os.SameFile(info, original)) {
		return nil, ErrStorage
	}
	same := func() bool { current, err := os.Lstat(target); return err == nil && os.SameFile(info, current) }
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, ErrStorage
	}
	var results []SyncEvidence
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := entry.Name()
		if !contracts.ValidBackupID(id) {
			continue
		}
		b, err := r.load(filepath.Join(root, id), id)
		if err != nil {
			return nil, ErrVerification
		}
		if b.ProjectID != project {
			continue
		}
		if !same() {
			return nil, ErrStorage
		}
		pass, err := r.SyncExport(ctx, id, filepath.Join(target, id))
		if err != nil {
			return nil, err
		}
		if pass.Backup != b || !same() {
			return nil, ErrVerification
		}
		results = append(results, pass)
	}
	if len(results) == 0 {
		return nil, errInvalid
	}
	return results, nil
}
