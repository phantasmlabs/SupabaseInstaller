package dbbackup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
)

// ExtractPoint is deliberately an offline, explicit CLI operation. Materialize
// only authenticated project assets in a new private sibling of the staging
// directory, never in a live project or a caller's pre-existing directory.
func (r *Repository) ExtractPoint(ctx context.Context, id, target string) (contracts.DatabaseBackup, error) {
	if target == "" {
		return contracts.DatabaseBackup{}, errInvalid
	}
	return r.drillPoint(ctx, id, target, nil)
}

func (r *Repository) validExtractionTarget(target string) bool {
	parent := filepath.Dir(target)
	if !filepath.IsAbs(target) || filepath.Clean(target) != target || target == "/" {
		return false
	}
	repository, err := filepath.EvalSymlinks(r.root)
	if err != nil || target == repository || strings.HasPrefix(target, repository+"/") {
		return false
	}
	real, err := filepath.EvalSymlinks(parent)
	if err != nil || real != parent {
		return false
	}
	_, err = os.Lstat(target)
	return errors.Is(err, os.ErrNotExist)
}

func (r *Repository) drillPoint(ctx context.Context, id, target string, identity *pointIdentity) (contracts.DatabaseBackup, error) {
	var empty contracts.DatabaseBackup
	if !contracts.ValidBackupID(id) || target != "" && !r.validExtractionTarget(target) {
		return empty, errInvalid
	}
	dir := filepath.Join(r.root, id)
	b, err := r.load(dir, id)
	if err != nil || b.Scope != contracts.BackupScopeLocal {
		return empty, errInvalid
	}
	stats, err := r.verifyPoint(ctx, dir, b, identity)
	if err != nil || stats != b.Assets {
		return empty, ErrVerification
	}
	if target == "" {
		return b, nil
	}
	parent := filepath.Dir(target)
	stage, err := os.MkdirTemp(parent, ".local-recovery-")
	if err != nil {
		return empty, ErrStorage
	}
	defer os.RemoveAll(stage)
	sink := func(e pointFile) (io.WriteCloser, error) {
		name := filepath.Join(stage, e.Path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return nil, ErrStorage
		}
		mode := os.FileMode(0600)
		if e.Executable {
			mode = 0700
		}
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return nil, ErrStorage
		}
		for k, v := range e.Attributes {
			if err = unix.Fsetxattr(int(f.Fd()), "user.supabase."+k, []byte(v), 0); err != nil {
				f.Close()
				return nil, ErrStorage
			}
		}
		return &pointOutput{f}, nil
	}
	_, gen, err := r.readPoint(ctx, dir, b, sink, nil)
	if err != nil {
		return empty, ErrVerification
	}
	if os.Symlink("generations/"+gen, filepath.Join(stage, ".manager-runtime", "current")) != nil || syncDir(stage) != nil || ctx.Err() != nil {
		return empty, ErrStorage
	}
	if publishPoint(stage, target) != nil || syncDir(parent) != nil {
		return empty, ErrStorage
	}
	return b, nil
}

type pointOutput struct{ *os.File }

func (f *pointOutput) Close() error { return errors.Join(f.Sync(), f.File.Close()) }
