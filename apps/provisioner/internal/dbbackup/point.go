package dbbackup

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"supabase-manager/internal/contracts"
)

type pointVerifier interface {
	verifyCatalog(context.Context, contracts.DatabaseBackup, io.Reader, *pointCatalog) error
}

func pointAAD(b contracts.DatabaseBackup) string {
	return pointFormat + "/" + b.BackupID + "/" + b.ProjectID + "/" + b.SHA256
}

func (r *Repository) sealPoint(ctx context.Context, stage, dir string, b *contracts.DatabaseBackup, before pointIndex) error {
	return r.sealPointWithMirror(ctx, stage, dir, b, before, nil)
}

func (r *Repository) sealPointWithMirror(ctx context.Context, stage, dir string, b *contracts.DatabaseBackup, before pointIndex, mirror *r2Mirror) error {
	index, err := json.Marshal(before)
	if err != nil || len(index) > pointMaxIndex {
		return ErrPointChanged
	}
	f, err := os.OpenFile(filepath.Join(stage, pointArtifact), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ErrStorage
	}
	hash := sha256.New()
	err = r.keys.writeArchive(io.MultiWriter(f, hash), pointAAD(*b), func(dst io.Writer) error {
		tw := tar.NewWriter(dst)
		if err := tw.WriteHeader(&tar.Header{Name: "inventory.json", Size: int64(len(index)), Mode: 0600, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(index); err != nil {
			return err
		}
		after, err := scanPointWithMirror(ctx, dir, *b, tw, nil, mirror)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(before, after) {
			return ErrPointChanged
		}
		return tw.Close()
	})
	if err != nil {
		_ = f.Close()
		if errors.Is(err, ErrPointChanged) || errors.Is(err, ErrPointCatalog) {
			return err
		}
		return ErrStorage
	}
	st, err := f.Stat()
	if errors.Join(err, f.Sync(), f.Close()) != nil {
		return ErrStorage
	}
	b.Assets = contracts.LocalBackupAssets{SHA256: hex.EncodeToString(hash.Sum(nil)), Bytes: st.Size(), Files: int64(len(before.Files))}
	return nil
}

type assetSink func(pointFile) (io.WriteCloser, error)

// Stream each verified regular file directly. The consumer may only write to
// a private staging directory. Never pass a caller-provided tar path to tar -x.
func (r *Repository) readPoint(ctx context.Context, dir string, b contracts.DatabaseBackup, sink assetSink, identity *pointIdentity) (*pointCatalog, string, error) {
	if b.Scope != contracts.BackupScopeLocal || b.Validate(b.DatabaseBackupRequest) != nil {
		return nil, "", errInvalid
	}
	name := filepath.Join(dir, pointArtifact)
	st, err := os.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() != b.Assets.Bytes {
		return nil, "", errInvalid
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, "", errInvalid
	}
	defer f.Close()
	var catalog *pointCatalog
	var index pointIndex
	err = r.keys.withSealedFile(f, b.Assets.Bytes, b.Assets.SHA256, pointAAD(b), func(src io.Reader) error {
		tr := tar.NewReader(src)
		h, err := tr.Next()
		if err != nil || h.Name != "inventory.json" || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > pointMaxIndex {
			return errInvalid
		}
		raw, err := io.ReadAll(tr)
		if err != nil || json.Unmarshal(raw, &index) != nil || (index.Format != pointFormat && index.Format != r2Format) || !generationName.MatchString(index.Generation) ||
			len(index.Files) > pointMaxFiles || int64(len(index.Files)) != b.Assets.Files {
			return errInvalid
		}
		check := newPointCheck()
		last := ""
		for _, entry := range index.Files {
			h, err = tr.Next()
			if err != nil || h.Typeflag != tar.TypeReg || !index.allowed(h.Name) || entry.Path != h.Name || h.Name <= last || h.Size != entry.Size {
				return errInvalid
			}
			last = h.Name
			for k := range entry.Attributes {
				if !attrName(k) || entry.MD5 == "" {
					return errInvalid
				}
			}
			got := pointFile{Path: entry.Path, Size: entry.Size}
			if sink == nil {
				err = check.hashFile(ctx, &got, tr, io.Discard)
			} else {
				out, openErr := sink(entry)
				if openErr != nil {
					return openErr
				}
				err = errors.Join(check.hashFile(ctx, &got, tr, out), out.Close())
			}
			if err != nil || entry.SHA256 != got.SHA256 || entry.MD5 != got.MD5 {
				return errInvalid
			}
		}
		if _, err = tr.Next(); err != io.EOF {
			return errInvalid
		}
		catalog, err = check.validate(b, index)
		if err == nil && identity != nil {
			if identity.expectedAssets != "" && installerAssets(check, index) != identity.expectedAssets {
				return ErrVerification
			}
			err = identity.prepare(check.private[runtimePrefix+index.Generation+"/.env"], b, check.meta.BackupSystemID)
			catalog.identity = identity
		}
		return err
	})
	if err != nil {
		return nil, "", err
	}
	catalog.totals.SHA256, catalog.totals.Bytes = b.Assets.SHA256, b.Assets.Bytes
	return catalog, index.Generation, nil
}

func (r *Repository) verifyPoint(ctx context.Context, dir string, b contracts.DatabaseBackup, identity *pointIdentity) (contracts.LocalBackupAssets, error) {
	return r.verifyPointObjects(ctx, dir, b, identity, nil)
}

func (r *Repository) verifyPointObjects(ctx context.Context, dir string, b contracts.DatabaseBackup, identity *pointIdentity, objects objectIndex) (contracts.LocalBackupAssets, error) {
	var empty contracts.LocalBackupAssets
	verifier, ok := r.engine.(pointVerifier)
	if !ok {
		return empty, ErrVerification
	}
	catalog, _, err := r.readPoint(ctx, dir, b, nil, identity)
	if err != nil {
		return empty, ErrVerification
	}
	if objects != nil && !catalog.storage {
		return empty, ErrPointCatalog
	}
	catalog.objects = objects
	err = r.consumeBase(dir, b, func(src io.Reader) error { return verifier.verifyCatalog(ctx, b, src, catalog) })
	if identity != nil && !identity.matched && !errors.Is(err, ErrPointCatalog) {
		return empty, ErrVerification
	}
	if err != nil || len(catalog.remaining) != 0 {
		if errors.Is(err, ErrPointCatalog) || err == nil {
			return empty, ErrPointCatalog
		}
		return empty, ErrVerification
	}
	return catalog.totals, nil
}
