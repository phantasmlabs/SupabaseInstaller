// Package haagentfs provides descriptor-relative, non-replacing file operations
// for the Agent's private per-node directories. All names are single components.
package haagentfs

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var errUnavailable = errors.New("unsafe HA file")

func component(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// Resolve the configured root one component at a time. Do not let a symlink
// in an ancestor redirect the store, even if the final directory is genuine.
func OpenRoot(root string) (int, error) {
	if !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root {
		return -1, errUnavailable
	}
	// macOS gives TempDir a system alias. Open its canonical prefix directly
	// without following any user-controlled symlink.
	if runtime.GOOS == "darwin" && (strings.HasPrefix(root, "/var/") || strings.HasPrefix(root, "/tmp/")) {
		root = "/private" + root
	}
	dir, err := unix.Open("/", directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(root[1:], "/") {
		next, err := unix.Openat(dir, part, directoryFlags, 0)
		unix.Close(dir)
		if err != nil {
			return -1, err
		}
		dir = next
	}
	return dir, nil
}

func PrivateDir(parent int, name string, create bool) (int, error) {
	if !component(name) {
		return -1, errUnavailable
	}
	if create {
		if err := unix.Mkdirat(parent, name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, err
		}
		if err := unix.Fsync(parent); err != nil {
			return -1, err
		}
	}
	fd, err := unix.Openat(parent, name, directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
		unix.Close(fd)
		return -1, errUnavailable
	}
	return fd, nil
}

func SameDir(base, dir int, name string) bool {
	var a, b unix.Stat_t
	return component(name) && unix.Fstat(dir, &a) == nil && unix.Fstatat(base, name, &b, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		a.Dev == b.Dev && a.Ino == b.Ino && b.Mode&unix.S_IFMT == unix.S_IFDIR
}

func Regular(st *unix.Stat_t) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&07777 == 0600 && st.Nlink == 1 && int(st.Uid) == os.Geteuid()
}

func ReadFile(dir int, name string, limit int64) ([]byte, error) {
	if !component(name) {
		return nil, errUnavailable
	}
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || !Regular(&st) || st.Size < 1 || st.Size > limit {
		return nil, errUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(f, st.Size+1))
	if err != nil || int64(len(raw)) != st.Size {
		clear(raw)
		return nil, errUnavailable
	}
	return raw, nil
}

func WriteNew(dir int, name string, data []byte) error {
	if !component(name) {
		return errUnavailable
	}
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = unix.Unlinkat(dir, name, 0)
	}
	return err
}

// PublishFile writes to a temporary sibling outside the destination when
// staging and dir differ. A crash cannot leave a partial destination file.
func PublishFile(staging, dir int, name string, proof []byte) error {
	temp := ".record-" + rand.Text()
	if err := WriteNew(staging, temp, proof); err != nil {
		return err
	}
	if err := PublishExclusive(staging, temp, dir, name); err != nil {
		_ = unix.Unlinkat(staging, temp, 0)
		return err
	}
	if err := unix.Fsync(dir); err != nil || staging == dir {
		return err
	}
	return unix.Fsync(staging)
}

// PublishExclusive atomically moves an entry without replacing an existing one.
func PublishExclusive(fromDir int, from string, toDir int, to string) error {
	if !component(from) || !component(to) {
		return errUnavailable
	}
	return publishExclusive(fromDir, from, toDir, to)
}

// Names reads a bounded number of entries. All callers receive an independent
// file offset, including when the directory is scanned several times.
func Names(dir, limit int) ([]string, error) {
	fd, err := unix.Openat(dir, ".", directoryFlags, 0)
	if err != nil {
		return nil, err
	}
	d := os.NewFile(uintptr(fd), ".")
	defer d.Close()
	names, err := d.Readdirnames(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) || len(names) > limit {
		return nil, errUnavailable
	}

	return names, nil
}

func Lock(ctx context.Context, dir int) error {
	for {
		if err := unix.Flock(dir, unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}
