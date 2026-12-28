package dbbackup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"supabase-manager/internal/contracts"
)

const (
	artifact = "database.tar.gz.enc"
	manifest = "manifest.json"
	keyProof = ".repository-key-v1"
)

var (
	ErrBusy         = errors.New("database backup already running")
	ErrSource       = errors.New("database source unavailable")
	ErrVerification = errors.New("database backup verification failed")
	ErrReplication  = errors.New("local replication connection unavailable")
	ErrStorage      = errors.New("backup repository unavailable")
)

type Repository struct {
	root   string
	keys   keys
	engine Engine
}

type Engine interface {
	Capture(context.Context, string, *contracts.DatabaseBackup, io.Writer) error
	Verify(context.Context, contracts.DatabaseBackup, io.Reader, bool) error
}

func Open(root, keyFile string, engine Engine) (*Repository, error) {
	if root == "/" || !filepath.IsAbs(root) || filepath.Clean(root) != root || engine == nil ||
		filepath.Clean(keyFile) != keyFile || strings.HasPrefix(keyFile, root+"/") {
		return nil, ErrStorage
	}
	st, err := os.Lstat(root)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
		return nil, ErrStorage
	}
	k, err := readKeys(keyFile)
	if err != nil {
		return nil, ErrStorage
	}
	r := &Repository{root: root, keys: k, engine: engine}
	if _, err := r.checkKey(); err != nil {
		return nil, err
	}
	return r, nil
}

// Avoid silently mixing backups made with different keys after an upgrade.
// A single copied backup remains independently verifiable without this file.
func (r *Repository) checkKey() (bool, error) {
	path := filepath.Join(r.root, keyProof)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() != sha256.Size {
		return false, ErrStorage
	}
	data, err := os.ReadFile(path)
	if err != nil || !hmac.Equal(data, r.keys.sign([]byte(keyProof))) {
		return false, ErrStorage
	}
	return true, nil
}

// Called while holding the writer lock. Only initialize an empty repository.
// A copy containing earlier backups but no repository proof is read-only.
func (r *Repository) bindWriteKey() error {
	if bound, err := r.checkKey(); bound || err != nil {
		return err
	}
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return ErrStorage
	}
	for _, entry := range entries {
		if contracts.ValidBackupID(entry.Name()) {
			return ErrStorage
		}
	}
	f, err := os.CreateTemp(r.root, ".partial-key-")
	if err != nil {
		return ErrStorage
	}
	defer os.Remove(f.Name())
	_, err = f.Write(r.keys.sign([]byte(keyProof)))
	if errors.Join(err, f.Sync(), f.Close()) != nil || os.Rename(f.Name(), filepath.Join(r.root, keyProof)) != nil || syncDir(r.root) != nil {
		return ErrStorage
	}
	return nil
}

func (r *Repository) load(dir, id string) (contracts.DatabaseBackup, error) {
	var b contracts.DatabaseBackup
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() {
		return b, errInvalid
	}
	path := filepath.Join(dir, manifest)
	st, err = os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 8192 {
		return b, errInvalid
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return b, errInvalid
	}
	var signed struct {
		Backup    json.RawMessage `json:"backup"`
		Signature []byte          `json:"signature"`
	}
	if json.Unmarshal(data, &signed) != nil || !hmac.Equal(signed.Signature, r.keys.sign(signed.Backup)) ||
		json.Unmarshal(signed.Backup, &b) != nil || b.BackupID != id || b.Validate(b.DatabaseBackupRequest) != nil {
		return b, errInvalid
	}
	return b, nil
}

func writeManifest(dir string, k keys, b contracts.DatabaseBackup) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(struct {
		Backup    json.RawMessage `json:"backup"`
		Signature []byte          `json:"signature"`
	}{raw, k.sign(raw)})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, manifest), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(encoded)
	return errors.Join(err, f.Sync(), f.Close())
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (r *Repository) verify(ctx context.Context, dir string, b contracts.DatabaseBackup, drill bool) error {
	if b.Scope == contracts.BackupScopeLocal {
		stats, err := r.verifyPoint(ctx, dir, b, nil)
		if err != nil || stats != b.Assets {
			return ErrVerification
		}
		return nil
	}
	return r.consumeBase(dir, b, func(src io.Reader) error { return r.engine.Verify(ctx, b, src, drill) })
}

func (r *Repository) consumeBase(dir string, b contracts.DatabaseBackup, consume func(io.Reader) error) error {
	path := filepath.Join(dir, artifact)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != b.Bytes {
		return errInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return r.keys.withArchive(f, b, consume)
}

func (r *Repository) Verify(ctx context.Context, id string, drill bool) (contracts.DatabaseBackup, error) {
	if !contracts.ValidBackupID(id) {
		return contracts.DatabaseBackup{}, errInvalid
	}
	dir := filepath.Join(r.root, id)
	b, err := r.load(dir, id)
	if err != nil {
		return contracts.DatabaseBackup{}, err
	}
	if err = r.verify(ctx, dir, b, drill); err != nil {
		return contracts.DatabaseBackup{}, err
	}
	return b, nil
}

// Create serializes writers on a host. A replay verifies the committed
// artifact without taking another backup. Recovery never re-runs capture.
func (r *Repository) Create(ctx context.Context, req contracts.DatabaseBackupRequest, projectDir, templateHash string, recoverOnly bool) (contracts.DatabaseBackup, error) {
	return r.create(ctx, req, projectDir, templateHash, recoverOnly, nil)
}

func (r *Repository) create(ctx context.Context, req contracts.DatabaseBackupRequest, projectDir, templateHash string, recoverOnly bool, mirror *r2Mirror) (contracts.DatabaseBackup, error) {
	var empty contracts.DatabaseBackup
	if !req.Valid() {
		return empty, errInvalid
	}
	lock, err := os.Open(r.root)
	if err != nil {
		return empty, ErrStorage
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return empty, ErrBusy
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if _, e := os.Lstat(filepath.Join(r.root, prunedPrefix+req.BackupID)); !errors.Is(e, os.ErrNotExist) {
		return empty, ErrStorage
	}
	dest := filepath.Join(r.root, req.BackupID)
	if _, err = os.Lstat(dest); err == nil {
		if mirror != nil {
			return empty, ErrStorage
		}
		b, err := r.load(dest, req.BackupID)
		if err != nil || b.Validate(req) != nil {
			return empty, ErrVerification
		}
		if b.Scope == contracts.BackupScopeLocal {
			if stats, err := r.verifyPoint(ctx, dest, b, &pointIdentity{}); err != nil || stats != b.Assets {
				return empty, ErrVerification
			}
		} else if r.verify(ctx, dest, b, false) != nil {
			return empty, ErrVerification
		}
		return b, nil
	}
	if !errors.Is(err, os.ErrNotExist) || recoverOnly {
		return empty, ErrStorage
	}
	if err := r.bindWriteKey(); err != nil {
		return empty, err
	}
	stage, err := os.MkdirTemp(r.root, ".partial-")
	if err != nil {
		return empty, ErrStorage
	}
	defer os.RemoveAll(stage)
	b := contracts.DatabaseBackup{DatabaseBackupRequest: req, TemplateSHA256: templateHash, Format: contracts.DatabaseBackupFormat}
	// Pre-scan outside the write lock. The same inventory must match the
	// encrypted archive made during the lock and the recovered database.
	var before pointIndex
	if req.Scope == contracts.BackupScopeLocal {
		before, err = scanPointWithMirror(ctx, projectDir, b, nil, nil, mirror)
		if err != nil {
			return empty, err
		}
	}
	capture := func(ctx context.Context) error {
		if err := r.captureBase(ctx, stage, projectDir, &b); err != nil {
			return err
		}
		if req.Scope == contracts.BackupScopeLocal {
			return r.sealPointWithMirror(ctx, stage, projectDir, &b, before, mirror)
		}
		return nil
	}
	if req.CoordinateStorage {
		coordinator, ok := r.engine.(storageCoordinator)
		if !ok {
			return empty, ErrCoordination
		}
		b.StorageLockMS, err = coordinator.withStorageLock(ctx, projectDir, &b, capture)
		if err == nil && (b.StorageLockMS < 1 || b.StorageLockMS > contracts.MaxStorageLockMS) {
			return empty, ErrCoordination
		}
	} else {
		err = capture(ctx)
	}
	if err != nil {
		return empty, err
	}
	// The source is writable again before booting the isolated verifier.
	if req.Scope == contracts.BackupScopeLocal {
		identity := &pointIdentity{}
		if mirror != nil {
			if b.SystemID != mirror.binding.System || b.ImageID != mirror.binding.Image || !dockerID.MatchString(mirror.binding.Assets) {
				return empty, ErrVerification
			}
			identity.expectedAssets = mirror.binding.Assets
		}
		b.Assets, err = r.verifyPoint(ctx, stage, b, identity)
		if err != nil {
			return empty, err
		}
	} else if r.verify(ctx, stage, b, false) != nil {
		return empty, ErrVerification
	}
	if b.Validate(req) != nil {
		return empty, ErrVerification
	}
	if err = writeManifest(stage, r.keys, b); err != nil {
		return empty, ErrStorage
	}
	saved, err := r.load(stage, req.BackupID)
	if err != nil || saved != b || ctx.Err() != nil {
		return empty, ErrVerification
	}
	if syncDir(stage) != nil || os.Rename(stage, dest) != nil || syncDir(r.root) != nil {
		return empty, ErrStorage
	}
	return b, nil
}

func (r *Repository) captureBase(ctx context.Context, stage, projectDir string, b *contracts.DatabaseBackup) error {
	file, err := os.OpenFile(filepath.Join(stage, artifact), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ErrStorage
	}
	hash := sha256.New()
	err = r.keys.writeArchive(io.MultiWriter(file, hash), b.BackupID, func(dst io.Writer) error {
		return r.engine.Capture(ctx, projectDir, b, dst)
	})
	if err != nil {
		file.Close()
		return err
	}
	info, err := file.Stat()
	if errors.Join(err, file.Sync(), file.Close()) != nil {
		return ErrStorage
	}
	b.Bytes = info.Size()
	b.SHA256 = hex.EncodeToString(hash.Sum(nil))
	b.CreatedAt = time.Now().UTC()
	return nil
}
