package dbbackup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

const (
	pointArtifact  = "local.tar.gz.enc"
	pointFormat    = "local-files-v1"
	pointMaxIndex  = 64 << 20
	pointMaxFiles  = 100000
	storagePrefix  = "volumes/storage/"
	functionPrefix = "volumes/functions/"
	templatePrefix = ".manager-template/files/"
	runtimePrefix  = ".manager-runtime/generations/"
)

var (
	ErrPointChanged = errors.New("local recovery point changed or incomplete")
	ErrPointCatalog = errors.New("local object inventory did not match restored PostgreSQL")
	generationName  = regexp.MustCompile("^generation-[0-9]+$")
)

// This manifest is private. Only aggregate counts and the ciphertext hash
// leave the Provisioner. No object key, release name or secret is public.
type pointIndex struct {
	Format     string      `json:"format"`
	Generation string      `json:"generation"`
	Files      []pointFile `json:"files"`
}

type pointFile struct {
	Path       string            `json:"path"`
	Size       int64             `json:"size"`
	SHA256     string            `json:"sha256"`
	MD5        string            `json:"md5,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Executable bool              `json:"executable,omitempty"`
}

func validPointPath(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\\x00\r\n") && len(name) <= 4096
}

func (p *pointIndex) allowed(name string) bool {
	return validPointPath(name) && (name == "project.json" || strings.HasPrefix(name, storagePrefix) || strings.HasPrefix(name, functionPrefix) || strings.HasPrefix(name, templatePrefix) || strings.HasPrefix(name, runtimePrefix+p.Generation+"/"))
}

// Check every ancestor, not only the leaf. OpenRoot confines lookups and
// O_NOFOLLOW plus the identity checks reject a link or file replacement.
func plainDirectory(root *os.Root, name string) error {
	for current := name; current != "."; current = path.Dir(current) {
		st, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return ErrPointChanged
		}
	}
	return nil
}

func pointPaths(root *os.Root) (pointIndex, error) {
	return managedPaths(root, true)
}

func managedPaths(root *os.Root, includeStorage bool) (pointIndex, error) {
	var index pointIndex
	if plainDirectory(root, ".manager-runtime") != nil {
		return index, ErrPointChanged
	}
	target, err := root.Readlink(".manager-runtime/current")
	if err != nil || !strings.HasPrefix(target, "generations/") || !generationName.MatchString(strings.TrimPrefix(target, "generations/")) {
		return index, ErrPointChanged
	}
	index.Generation = strings.TrimPrefix(target, "generations/")
	index.Format = pointFormat
	index.Files = []pointFile{{Path: "project.json"}}
	pathBytes := 0
	prefixes := []string{runtimePrefix + index.Generation + "/", templatePrefix, functionPrefix}
	if includeStorage {
		prefixes = append(prefixes, storagePrefix)
	}
	for _, prefix := range prefixes {
		dir := strings.TrimSuffix(prefix, "/")
		if err := plainDirectory(root, dir); err != nil {
			if (prefix == storagePrefix || prefix == functionPrefix) && errors.Is(err, fs.ErrNotExist) && plainDirectory(root, "volumes") == nil {
				continue
			}
			return index, ErrPointChanged
		}
		err = fs.WalkDir(root.FS(), dir, func(name string, d fs.DirEntry, err error) error {
			if err != nil || !validPointPath(name) {
				return ErrPointChanged
			}
			if d.IsDir() {
				return nil
			}
			pathBytes += len(name)
			if !d.Type().IsRegular() || !index.allowed(name) || len(index.Files) >= pointMaxFiles || pathBytes > pointMaxIndex {
				return ErrPointChanged
			}
			index.Files = append(index.Files, pointFile{Path: name})
			return nil
		})
		if err != nil {
			return index, ErrPointChanged
		}
	}
	sort.Slice(index.Files, func(i, j int) bool { return index.Files[i].Path < index.Files[j].Path })
	return index, nil
}

func attrName(s string) bool {
	switch s {
	case "cache-control", "content-type", "content-encoding", "etag":
		return true
	}
	return false
}

// Match Supabase's file adapter on Linux and Darwin. Only its object
// attributes are portable, never ACLs or host-specific security labels.
func readObjectAttrs(file *os.File) (map[string]string, error) {
	fd := int(file.Fd())
	var attrs map[string]string
	n, err := unix.Flistxattr(fd, nil)
	if err != nil || n > 1<<20 {
		return nil, ErrPointChanged
	}
	if n == 0 {
		return nil, nil
	}
	buf := make([]byte, n)
	if got, err := unix.Flistxattr(fd, buf); err != nil || got != n {
		return nil, ErrPointChanged
	}
	for _, k := range strings.Split(string(buf), "\x00") {
		key, ok := strings.CutPrefix(k, "user.supabase.")
		if !ok {
			key, ok = strings.CutPrefix(k, "com.apple.metadata.supabase.")
		}
		if !ok {
			continue
		}
		if !attrName(key) {
			return nil, ErrPointChanged
		}
		n, err := unix.Fgetxattr(fd, k, nil)
		if err != nil || n > 65536 {
			return nil, ErrPointChanged
		}
		value := make([]byte, n)
		if got, err := unix.Fgetxattr(fd, k, value); err != nil || got != n || !utf8.Valid(value) {
			return nil, ErrPointChanged
		}
		if attrs == nil {
			attrs = map[string]string{}
		}
		if _, ok := attrs[key]; ok {
			return nil, ErrPointChanged
		}
		attrs[key] = string(value)
	}
	return attrs, nil
}

type pointCheck struct {
	meta projectfs.Metadata
	// Only small release records and the active environment are retained.
	private      map[string][]byte
	privateBytes int64
	template     hash.Hash
}

func newPointCheck() *pointCheck {
	return &pointCheck{private: map[string][]byte{}, template: sha256.New()}
}

func (c *pointCheck) hashFile(ctx context.Context, entry *pointFile, src io.Reader, dst io.Writer) error {
	name := entry.Path
	digest := sha256.New()
	writers := []io.Writer{digest, dst}
	template := strings.HasPrefix(name, templatePrefix)
	if template {
		c.template.Write([]byte(strings.TrimPrefix(name, templatePrefix) + "\x00"))
		writers = append(writers, c.template)
	}
	var etag hash.Hash
	if strings.HasPrefix(name, storagePrefix) {
		// FileBackend's default ETag is MD5. The independent integrity
		// check for every file uses SHA-256 and authenticated encryption.
		etag = md5.New()
		writers = append(writers, etag)
	}
	var small bytes.Buffer
	_, runtimeFile, _ := strings.Cut(strings.TrimPrefix(name, runtimePrefix), "/")
	_, releaseFile, _ := strings.Cut(strings.TrimPrefix(name, functionPrefix+".manager/"), "/")
	critical := name == "project.json" || strings.HasPrefix(name, runtimePrefix) && (runtimeFile == ".env" || runtimeFile == ".env.functions") ||
		strings.HasPrefix(name, functionPrefix+".manager/") && (releaseFile == "active" || releaseFile == "releases/state.json")
	if critical {
		if entry.Size < 0 || entry.Size > 16<<20-c.privateBytes {
			return ErrPointChanged
		}
		c.privateBytes += entry.Size
		writers = append(writers, &small)
	}
	if _, err := io.CopyN(io.MultiWriter(writers...), pointReader{ctx, src}, entry.Size); err != nil {
		return err
	}
	entry.SHA256 = hex.EncodeToString(digest.Sum(nil))
	if etag != nil {
		entry.MD5 = hex.EncodeToString(etag.Sum(nil))
	}
	if template {
		c.template.Write([]byte{0})
	}
	if name == "project.json" {
		if json.Unmarshal(small.Bytes(), &c.meta) != nil {
			return ErrPointChanged
		}
	} else if critical {
		c.private[name] = small.Bytes()
	}
	return nil
}

type pointReader struct {
	ctx context.Context
	r   io.Reader
}

func (r pointReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (c *pointCheck) scanFile(ctx context.Context, root *os.Root, entry *pointFile, tw *tar.Writer) error {
	name := entry.Path
	if plainDirectory(root, path.Dir(name)) != nil {
		return ErrPointChanged
	}
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return ErrPointChanged
	}
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrPointChanged
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, st) || info.Size() != st.Size() {
		return ErrPointChanged
	}
	entry.Size, entry.Executable = info.Size(), info.Mode()&0111 != 0
	if strings.HasPrefix(name, storagePrefix) {
		if entry.Attributes, err = readObjectAttrs(f); err != nil {
			return err
		}
	}
	var dst io.Writer = io.Discard
	if tw != nil {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0600, Size: entry.Size}); err != nil {
			return err
		}
		dst = tw
	}
	if err = c.hashFile(ctx, entry, f, dst); err != nil {
		return err
	}
	end, err := root.Lstat(name)
	if err != nil || !os.SameFile(st, end) || !end.ModTime().Equal(st.ModTime()) || end.Size() != entry.Size {
		return ErrPointChanged
	}
	return nil
}

// The first pass precedes pg_basebackup. The second streams into the encrypted
// archive and must describe the exact same generation and file contents.
func scanPoint(ctx context.Context, dir string, b contracts.DatabaseBackup, tw *tar.Writer) (pointIndex, error) {
	return scanPointCatalog(ctx, dir, b, tw, nil)
}
func scanPointCatalog(ctx context.Context, dir string, b contracts.DatabaseBackup, tw *tar.Writer, out **pointCatalog) (pointIndex, error) {
	return scanPointWithMirror(ctx, dir, b, tw, out, nil)
}
func scanPointWithMirror(ctx context.Context, dir string, b contracts.DatabaseBackup, tw *tar.Writer, out **pointCatalog, mirror *r2Mirror) (pointIndex, error) {
	var empty pointIndex
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || filepath.Base(dir) != b.Slug {
		return empty, ErrPointChanged
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return empty, ErrPointChanged
	}
	defer root.Close()
	index, err := managedPaths(root, mirror == nil)
	if err != nil {
		return empty, err
	}
	check := newPointCheck()
	var indexBytes int
	for i := range index.Files {
		if err = check.scanFile(ctx, root, &index.Files[i], tw); err != nil {
			return empty, ErrPointChanged
		}
		// Reject oversized attribute inventories while scanning, before
		// buffering the complete private manifest for encryption.
		encoded, err := json.Marshal(index.Files[i])
		indexBytes += len(encoded) + 1
		if err != nil || indexBytes > pointMaxIndex {
			return empty, ErrPointChanged
		}
	}
	after, err := managedPaths(root, mirror == nil)
	if err != nil || after.Generation != index.Generation || len(after.Files) != len(index.Files) {
		return empty, ErrPointChanged
	}
	for i, e := range index.Files {
		if after.Files[i].Path != e.Path {
			return empty, ErrPointChanged
		}
	}
	if mirror != nil {
		if err = mirror.appendTo(ctx, check, &index, tw); err != nil {
			return empty, err
		}
	}
	catalog, err := check.validate(b, index)
	if err != nil {
		return empty, err
	}
	if out != nil {
		*out = catalog
	}
	return index, nil
}
