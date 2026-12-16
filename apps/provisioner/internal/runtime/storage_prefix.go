package runtime

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"supabase-manager/apps/provisioner/internal/render"
	"supabase-manager/internal/contracts"
)

var errStoragePrefix = errors.New("cannot establish the existing local Storage prefix")
var filePrefix = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,255}$`)

// A managed local bucket is a directory prefix inside the fixed bind mount.
// Read the selected generation before staging its replacement. The return
// value tells reconcile to recreate Storage even on a configuration no-op.
func (b *Backend) prepareStoragePrefix(input *render.Input) (bool, error) {
	cfg := input.Configuration.Storage
	if cfg.Backend != "" && cfg.Backend != contracts.StorageBackendLocal {
		return false, nil
	}
	// Password rotation also uses this path, independently of Reconcile.
	if err := b.projectFS.CheckReconcileProjectPath(input.Slug); err != nil {
		return false, errStoragePrefix
	}
	ref, err := b.projectFS.CurrentRuntimeGeneration(input.Slug)
	if err != nil {
		return false, errStoragePrefix
	}
	root, err := os.OpenRoot(ref.ProjectDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errStoragePrefix
	}
	defer root.Close()
	occupied, err := storageHasEntries(root)
	if err != nil {
		return false, errStoragePrefix
	}
	env, err := filepath.Rel(ref.ProjectDir, ref.EnvFile)
	if err != nil {
		return false, errStoragePrefix
	}
	if env == ".manager-runtime/current/.env" {
		// CurrentRuntimeGeneration returns the unselected path only if
		// no generation exists. A legacy project may still have a root .env.
		if !occupied {
			return false, nil
		}
		env = ".env"
	}
	prefix, known, err := previousFilePrefix(root, env)
	if err != nil || (occupied && !known) {
		return false, errStoragePrefix
	}
	if cfg.Bucket != "" {
		if occupied && cfg.Bucket != prefix {
			return false, errStoragePrefix
		}
		return false, nil
	}
	if known && (prefix != "" || occupied) {
		input.PreviousFilePrefix = &prefix
		return false, nil
	}
	return true, nil
}

// Check only the fixed managed directory. A single entry, including an
// empty subdirectory, is enough to preserve a legacy layout.
func storageHasEntries(root *os.Root) (bool, error) {
	var info os.FileInfo
	var err error
	for _, name := range []string{"volumes", "volumes/storage"} {
		info, err = root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || !info.IsDir() {
			return false, errStoragePrefix
		}
	}
	dir, err := root.Open("volumes/storage")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false, errStoragePrefix
	}
	_, err = dir.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	return err == nil, err
}

func previousFilePrefix(root *os.Root, name string) (string, bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", false, errStoragePrefix
	}
	f, err := root.Open(name)
	if err != nil {
		return "", false, errStoragePrefix
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", false, errStoragePrefix
	}
	values := map[string]string{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		key, raw, ok := strings.Cut(scanner.Text(), "=")
		key = strings.TrimSpace(key)
		if !ok || (key != "GLOBAL_S3_BUCKET" && key != "STORAGE_BACKEND") {
			continue
		}
		if _, duplicate := values[key]; duplicate {
			return "", false, errStoragePrefix
		}
		value := strings.TrimSpace(raw)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		values[key] = value
	}
	if scanner.Err() != nil {
		return "", false, errStoragePrefix
	}
	if backend, ok := values["STORAGE_BACKEND"]; ok && backend != "file" {
		return "", false, nil
	}
	prefix, ok := values["GLOBAL_S3_BUCKET"]
	if prefix != "" && (prefix == "." || prefix == ".." || !filePrefix.MatchString(prefix)) {
		return "", false, nil
	}
	return prefix, ok, nil
}
