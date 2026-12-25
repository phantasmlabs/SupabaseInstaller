package projectfs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// CheckEdge182 detects known removed APIs without executing tenant code or
// reporting tenant source. Treat opaque or linked sources as requiring review.
func CheckEdge182(project string) error {
	dir := filepath.Join(project, "volumes", "functions")
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == filepath.Join(dir, "main") {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
			return errors.New("review custom function assets before Edge Runtime upgrade")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, marker := range []string{"caches", "@huggingface/transformers", "onnxruntime"} {
			if bytes.Contains(data, []byte(marker)) {
				return errors.New("Edge Runtime 1.82 removes caches and built-in ONNX support; review custom functions before upgrading")
			}
		}
		return nil
	})
}
