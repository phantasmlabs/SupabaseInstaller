package dbbackup

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
)

const prunedPrefix = ".pruned-"

func (r *Repository) pruneToken(b contracts.DatabaseBackup, keep, days int) string {
	raw, _ := json.Marshal([]any{"sbi/prune/v1", b, keep, days})
	return hex.EncodeToString(r.keys.sign(raw))
}

type PruneReceipt struct {
	ProjectID     string    `json:"projectId"`
	BackupID      string    `json:"backupId"`
	ReleasedBytes int64     `json:"releasedBytes"`
	CheckedAt     time.Time `json:"checkedAt"`
}

// PruneBackup removes only the ciphertext of a single reviewed database-only
// backup. Keep the authenticated manifest as a permanent idempotency record.
// A replay after the atomic rename can only finish that same removal.
func (r *Repository) PruneBackup(ctx context.Context, project, id, target, confirmation string, keep, days int) (PruneReceipt, error) {
	var empty PruneReceipt
	if !contracts.ValidBackupID(project) || !contracts.ValidBackupID(id) || len(confirmation) != 64 || !canonicalTarget(target) || keep < 1 || keep > 10000 || days < 1 || days > 36500 {
		return empty, errInvalid
	}
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil || root == target || strings.HasPrefix(target, root+"/") || strings.HasPrefix(root, target+"/") {
		return empty, errInvalid
	}
	if real, err := filepath.EvalSymlinks(target); err != nil || real != target {
		return empty, errInvalid
	}
	src, err := os.Open(root)
	if err != nil {
		return empty, ErrStorage
	}
	defer src.Close()
	if syscall.Flock(int(src.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return empty, ErrBusy
	}
	if bound, err := r.checkKey(); err != nil || !bound {
		return empty, ErrStorage
	}
	copyDir, err := os.OpenFile(target, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return empty, ErrStorage
	}
	defer copyDir.Close()
	if syscall.Flock(int(copyDir.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil {
		return empty, ErrBusy
	}
	info, err := copyDir.Stat()
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return empty, ErrStorage
	}
	names, err := copyDir.Readdirnames(2)
	if err != nil || len(names) != 1 || names[0] != id {
		return empty, ErrVerification
	}
	dest := &Repository{root: target, keys: r.keys, engine: r.engine}
	mirror := filepath.Join(target, id)
	b, err := dest.load(mirror, id)
	if err != nil || b.ProjectID != project || b.Scope != "" || confirmation != r.pruneToken(b, keep, days) {
		return empty, errInvalid
	}
	// Authenticate, decrypt and drill the exported database before removing
	// its local source. A signed manifest alone cannot prove recoverability.
	if err := dest.verify(ctx, mirror, b, true); err != nil {
		return empty, ErrVerification
	}
	live, retired := filepath.Join(root, id), filepath.Join(root, prunedPrefix+id)
	_, e := os.Lstat(retired)
	resume := e == nil
	if !resume && !errors.Is(e, os.ErrNotExist) {
		return empty, ErrStorage
	}
	dir := live
	if resume {
		if _, err := os.Lstat(live); !errors.Is(err, os.ErrNotExist) {
			return empty, ErrStorage
		}
		dir = retired
	} else {
		review, err := r.ReviewRetention(ctx, project, keep, days)
		if err != nil {
			return empty, err
		}
		approved := false
		for _, row := range review.Records {
			if row.BackupID == id && row.Disposition == "review_for_export" && row.PruneConfirmation == confirmation {
				approved = true
			}
		}
		if !approved {
			return empty, errInvalid
		}
	}
	if source, err := r.load(dir, id); err != nil || source != b {
		return empty, ErrVerification
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return empty, ErrStorage
	}
	hasData := false
	for _, file := range files {
		if file.Name() != artifact && file.Name() != manifest {
			return empty, errInvalid
		}
		local, err := file.Info()
		if err != nil || !local.Mode().IsRegular() || local.Sys().(*syscall.Stat_t).Nlink != 1 {
			return empty, ErrStorage
		}
		remote, err := os.Lstat(filepath.Join(mirror, file.Name()))
		if err != nil || os.SameFile(local, remote) {
			return empty, ErrVerification
		}
		if file.Name() == artifact {
			hasData = true
		}
	}
	if !resume && !hasData {
		return empty, ErrVerification
	}
	if resume && hasData {
		if err := auditPayload(ctx, filepath.Join(dir, artifact), b.SHA256, b.Bytes); err != nil {
			return empty, err
		}
	}
	if current, err := os.Lstat(target); err != nil || !os.SameFile(info, current) || ctx.Err() != nil {
		return empty, ErrStorage
	}
	if !resume && publishPoint(live, retired) != nil {
		return empty, ErrStorage
	}
	if syncDir(root) != nil {
		return empty, ErrStorage
	}
	receipt := PruneReceipt{ProjectID: project, BackupID: id, CheckedAt: time.Now().UTC()}
	if hasData {
		if ctx.Err() != nil || os.Remove(filepath.Join(retired, artifact)) != nil {
			return empty, ErrStorage
		}
		receipt.ReleasedBytes = b.Bytes
	}
	if syncDir(retired) != nil {
		return empty, ErrStorage
	}
	return receipt, nil
}
