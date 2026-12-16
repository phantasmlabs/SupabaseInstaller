package dbbackup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
)

// SyncEvidence counts only files transferred by this successful pass. A
// recovered, already staged segment does not count as another transfer.
type SyncEvidence struct {
	ExportEvidence
	Created        bool   `json:"created"`
	CopiedSegments uint64 `json:"copiedSegments"`
}

// SyncExport updates one independent, mounted export per backup ID. A new
// target uses Export's exclusive publication; an existing target must already
// be a privately held copy of exactly this signed backup. Its immutable base
// and the previous closed WAL prefix are verified, never copied over.
func (r *Repository) SyncExport(ctx context.Context, id, target string) (SyncEvidence, error) {
	return r.syncExport(ctx, id, target, nil)
}

// SyncExisting pins recurring syncs to a previously observed export directory.
// A missing or replaced mount must never initialize another export.
func (r *Repository) SyncExisting(ctx context.Context, id, target string, original os.FileInfo) (SyncEvidence, error) {
	if original == nil || !original.IsDir() {
		return SyncEvidence{}, errInvalid
	}
	return r.syncExport(ctx, id, target, original)
}

func (r *Repository) syncExport(ctx context.Context, id, target string, original os.FileInfo) (SyncEvidence, error) {
	var empty SyncEvidence
	if !contracts.ValidBackupID(id) || !canonicalTarget(target) {
		return empty, errInvalid
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) && original == nil {
		report, err := r.Export(ctx, id, target)
		if err != nil {
			return empty, err
		}
		return SyncEvidence{ExportEvidence: report, Created: true, CopiedSegments: report.Segments}, nil
	} else if err != nil {
		return empty, ErrStorage
	}
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil || target == root || strings.HasPrefix(target, root+"/") || strings.HasPrefix(root, target+"/") {
		return empty, errInvalid
	}
	if real, err := filepath.EvalSymlinks(target); err != nil || real != target {
		return empty, errInvalid
	}
	lock, err := os.OpenFile(target, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return empty, ErrStorage
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return empty, ErrBusy
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	info, err := lock.Stat()
	if err != nil || info.Mode().Perm() != 0700 || (original != nil && !os.SameFile(original, info)) {
		return empty, ErrStorage
	}
	// Reject a live repository or an unrelated folder. Never bind a key,
	// activate collection or advance a replication slot at the destination.
	names, err := lock.Readdirnames(2)
	if err != nil || len(names) != 1 || names[0] != id || checkedDir(target, false) != nil {
		return empty, errInvalid
	}
	src, dst := filepath.Join(root, id), filepath.Join(target, id)
	a, err := os.Lstat(src)
	if err != nil {
		return empty, ErrVerification
	}
	if d, err := os.Lstat(dst); err != nil || os.SameFile(a, d) || checkedDir(dst, false) != nil {
		return empty, errInvalid
	}
	b, err := r.load(src, id)
	if err != nil {
		return empty, ErrVerification
	}
	head, err := r.exportChain(b)
	if err != nil {
		return empty, err
	}
	dest := &Repository{root: target, keys: r.keys, engine: r.engine}
	if existing, err := dest.load(dst, id); err != nil || existing != b || dest.verify(ctx, dst, b, true) != nil {
		return empty, ErrVerification
	}
	copied, err := dest.appendExport(ctx, r, b, head)
	if err != nil {
		return empty, err
	}
	return SyncEvidence{ExportEvidence: ExportEvidence{Backup: b, Segments: head.Segments, ArchivedEndLSN: head.EndLSN, VerifiedAt: time.Now().UTC()}, CopiedSegments: copied}, nil
}

// appendExport publishes the signed head last. Recovery readers of the old
// head ignore any later files left after a crash. On retry those files must
// authenticate as part of exactly the same chain or we refuse to proceed.
func (dest *Repository) appendExport(ctx context.Context, src *Repository, b contracts.DatabaseBackup, head walChain) (uint64, error) {
	dir := dest.walDir(b)
	_, err := os.Lstat(dir)
	fresh := errors.Is(err, os.ErrNotExist)
	cursor := newChain(b)
	if !fresh {
		cursor, err = dest.readChain(b)
		if err != nil || cursor.State == "gap" || cursor.Segments == 0 || cursor.Segments > head.Segments {
			return 0, ErrWALGap
		}
		if err := dest.walkWAL(ctx, b, cursor, nil); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if head.Segments == cursor.Segments {
		if !fresh && head.TipSHA256 != cursor.TipSHA256 {
			return 0, ErrWALGap
		}
		return 0, nil
	}
	stage, err := os.MkdirTemp(filepath.Dir(dir), ".wal-sync-")
	if err != nil {
		return 0, ErrStorage
	}
	defer os.RemoveAll(stage)
	var pending []string
	for cursor.Segments < head.Segments {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		name := cursor.name(b) + ".enc"
		from := dir
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			if err := copyPrivate(ctx, filepath.Join(src.walDir(b), name), filepath.Join(stage, name), -2*segmentSize); err != nil {
				return 0, err
			}
			from = stage
			pending = append(pending, name)
		} else if fresh || err != nil {
			return 0, ErrStorage
		}
		tip, err := dest.readWALAt(from, b, cursor, io.Discard)
		if err != nil {
			return 0, ErrWALGap
		}
		cursor.TipSHA256 = tip
		cursor.Segments++
	}
	if cursor.TipSHA256 != head.TipSHA256 {
		return 0, ErrWALGap
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if fresh {
		if dest.writeRecord(stage, walHead, head) != nil || publishPoint(stage, dir) != nil || syncDir(filepath.Dir(dir)) != nil {
			return 0, ErrStorage
		}
	} else {
		for _, name := range pending {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if publishPoint(filepath.Join(stage, name), filepath.Join(dir, name)) != nil {
				return 0, ErrStorage
			}
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if syncDir(dir) != nil || dest.writeRecord(dir, walHead, head) != nil {
			return 0, ErrStorage
		}
	}
	return uint64(len(pending)), nil
}
