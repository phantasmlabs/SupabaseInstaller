package dbbackup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
)

// ExportEvidence describes an independently verified snapshot. A WAL boundary
// is the authenticated head observed before copying, never the live write LSN.
type ExportEvidence struct {
	Backup         contracts.DatabaseBackup `json:"backup"`
	Segments       uint64                   `json:"segments"`
	ArchivedEndLSN string                   `json:"archivedEndLsn,omitempty"`
	VerifiedAt     time.Time                `json:"verifiedAt"`
}

func copyPrivate(ctx context.Context, source, target string, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := os.OpenFile(source, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrStorage
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || (size > 0 && fi.Size() != size) || (size < 0 && fi.Size() > -size) {
		return ErrVerification
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return ErrStorage
	}
	defer out.Close()
	for remaining := fi.Size(); remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.CopyN(out, in, min(remaining, 4<<20))
		if err != nil {
			return ErrStorage
		}
		remaining -= n
	}
	var one [1]byte
	if n, e := in.Read(one[:]); n != 0 || e != io.EOF || out.Sync() != nil {
		return ErrStorage
	}
	return nil
}

// Export copies only the authenticated manifest, its named encrypted payloads
// and a closed WAL prefix. The key, collector state, partial uploads, live
// project files and all unrelated data stay outside the new repository.
func (r *Repository) Export(ctx context.Context, id, target string) (ExportEvidence, error) {
	var empty ExportEvidence
	if !contracts.ValidBackupID(id) || !canonicalTarget(target) || !r.validExtractionTarget(target) {
		return empty, errInvalid
	}
	src := filepath.Join(r.root, id)
	b, err := r.load(src, id)
	if err != nil {
		return empty, ErrVerification
	}
	parent := filepath.Dir(target)
	stage, err := os.MkdirTemp(parent, ".export-backup-")
	if err != nil {
		return empty, ErrStorage
	}
	defer os.RemoveAll(stage)
	dst := filepath.Join(stage, id)
	if err := os.Mkdir(dst, 0700); err != nil {
		return empty, ErrStorage
	}
	copyRepo := &Repository{root: stage, keys: r.keys, engine: r.engine}
	chain, err := r.exportChain(b)
	if err != nil {
		return empty, err
	}
	if err := copyPrivate(ctx, filepath.Join(src, manifest), filepath.Join(dst, manifest), -8192); err != nil {
		return empty, err
	}
	if err := copyPrivate(ctx, filepath.Join(src, artifact), filepath.Join(dst, artifact), b.Bytes); err != nil {
		return empty, err
	}
	if b.Scope == contracts.BackupScopeLocal {
		if err := copyPrivate(ctx, filepath.Join(src, pointArtifact), filepath.Join(dst, pointArtifact), b.Assets.Bytes); err != nil {
			return empty, err
		}
	}
	if chain.Segments > 0 {
		dest := copyRepo.walDir(b)
		if os.Mkdir(dest, 0700) != nil {
			return empty, ErrStorage
		}
		for n := uint64(0); n < chain.Segments; n++ {
			name := walName(b.Timeline, firstSegment(b)+n) + ".enc"
			if err := copyPrivate(ctx, filepath.Join(r.walDir(b), name), filepath.Join(dest, name), -2*segmentSize); err != nil {
				return empty, ErrWALGap
			}
		}
		if copyRepo.writeRecord(dest, walHead, chain) != nil || syncDir(dest) != nil {
			return empty, ErrStorage
		}
		if err := copyRepo.walkWAL(ctx, b, chain, nil); err != nil {
			return empty, ErrWALGap
		}
	}
	verified, err := copyRepo.Verify(ctx, id, true)
	if err != nil || verified != b {
		return empty, ErrVerification
	}
	if ctx.Err() != nil || syncDir(dst) != nil || syncDir(stage) != nil || publishPoint(stage, target) != nil || syncDir(parent) != nil {
		return empty, ErrStorage
	}
	return ExportEvidence{Backup: b, Segments: chain.Segments, ArchivedEndLSN: chain.EndLSN, VerifiedAt: time.Now().UTC()}, nil
}

// Snapshot an authenticated high-water mark. Ignore writes beyond this
// observation until the next pass. No collector state leaves the source.
func (r *Repository) exportChain(b contracts.DatabaseBackup) (walChain, error) {
	var chain walChain
	if _, err := os.Lstat(r.walDir(b)); err == nil {
		if b.Scope != "" {
			return chain, errInvalid
		}
		chain, err = r.readChain(b)
		if err != nil || chain.Segments == 0 || chain.State == "gap" {
			return chain, ErrWALGap
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return chain, ErrStorage
	} else if active, err := r.activeWAL(b.ProjectID); err != nil && !errors.Is(err, ErrWALInactive) || active.BackupID == b.BackupID {
		return chain, ErrWALGap
	}
	return chain, nil
}
