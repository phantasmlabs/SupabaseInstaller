package haworkspace

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/haagentfs"
)

var dataDirs = [...]string{"pgdata", "pgconfig", "etcd"}

// The receipt binds the request to all four directory inodes. A different
// empty directory with the same name and mode is still not ours to remove.
type layout struct {
	Nonce    [16]byte
	Inode    uint64
	Children [len(dataDirs)]uint64
}

func (w layout) pending() string { return "." + hex.EncodeToString(w.Nonce[:]) + ".pending" }

func (w *layout) decode(record, proof []byte) bool {
	if len(record) != sha256.Size+binary.Size(*w) {
		return false
	}
	raw := record[sha256.Size:]
	sum := sha256.Sum256(append(proof, raw...))
	if !bytes.Equal(sum[:], record[:sha256.Size]) {
		return false
	}
	_, err := binary.Decode(raw, binary.BigEndian, w)
	return err == nil
}

func inode(parent, child int) (uint64, error) {
	var a, b unix.Stat_t
	if unix.Fstat(parent, &a) != nil || unix.Fstat(child, &b) != nil || a.Dev != b.Dev || b.Ino == 0 {
		return 0, errUnavailable
	}
	return uint64(b.Ino), nil
}

func sameInode(parent, child int, expected uint64) bool {
	got, err := inode(parent, child)
	return err == nil && got == expected
}

func (w *layout) create(base int, bound string, proof []byte) error {
	// No configuration file may be written before durable ownership. A
	// failure before that point can leave only private, empty directories
	// with a random name that a subsequent attempt will never adopt.
	rand.Read(w.Nonce[:])
	if err := unix.Mkdirat(base, w.pending(), 0700); err != nil {
		return err
	}
	dir, err := haagentfs.PrivateDir(base, w.pending(), false)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	if w.Inode, err = inode(base, dir); err != nil {
		return err
	}
	for i, leaf := range dataDirs {
		if err := unix.Mkdirat(dir, leaf, 0700); err != nil {
			return err
		}
		child, err := haagentfs.PrivateDir(dir, leaf, false)
		if err != nil {
			return err
		}
		w.Children[i], err = inode(dir, child)
		unix.Close(child)
		if err != nil {
			return err
		}
	}
	if unix.Fsync(dir) != nil || !haagentfs.SameDir(base, dir, w.pending()) {
		return errUnavailable
	}
	raw, err := binary.Append(nil, binary.BigEndian, *w)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(append(proof, raw...))
	return haagentfs.PublishFile(base, base, bound, append(sum[:], raw...))
}

type phase int

const (
	complete  phase = iota // all three data directories and every file
	dcsActive              // a prior start authorized the original etcd directory
	building               // a private workspace may still lack configuration
	cleaning               // an interrupted removal may also lack directories
)

func (w layout) inspectChild(dir, i int, requireEmpty bool) error {
	fd, err := haagentfs.PrivateDir(dir, dataDirs[i], false)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if !sameInode(dir, fd, w.Children[i]) {
		return errUnavailable
	}
	if requireEmpty {
		if _, err := haagentfs.Names(fd, 0); err != nil {
			return errUnavailable
		}
	}
	if !haagentfs.SameDir(dir, fd, dataDirs[i]) {
		return errUnavailable
	}
	return nil
}

// Validate the whole tree before any deletion. Unknown entries, links,
// unsafe permissions, modified configuration and initialized data all stop
// the operation. Never walk into a data directory to inspect its contents.
func (w layout) inspect(dir int, files map[string][]byte, mode phase) error {
	names, err := haagentfs.Names(dir, len(files)+len(dataDirs))
	if err != nil || (mode == complete || mode == dcsActive) && len(names) != len(files)+len(dataDirs) {
		return errUnavailable
	}
	for _, name := range names {
		if slices.Contains(dataDirs[:], name) {
			continue
		}
		want, ok := files[name]
		if !ok {
			return errUnavailable
		}
		got, err := haagentfs.ReadFile(dir, name, 16<<10)
		if err != nil || !bytes.Equal(got, want) {
			return errUnavailable
		}
	}
	for i, leaf := range dataDirs {
		if mode == cleaning && !slices.Contains(names, leaf) {
			continue
		}
		if err := w.inspectChild(dir, i, mode != dcsActive || leaf != "etcd"); err != nil {
			return err
		}
	}
	return nil
}

func (w layout) remove(base, dir int, files map[string][]byte, mode phase) error {
	if w.inspect(dir, files, mode) != nil || !haagentfs.SameDir(base, dir, w.pending()) {
		return errUnavailable
	}
	for i, leaf := range dataDirs {
		err := w.inspectChild(dir, i, true)
		if mode == cleaning && errors.Is(err, unix.ENOENT) {
			continue
		}
		// rmdir is also the final kernel-enforced emptiness check.
		if err != nil || unix.Unlinkat(dir, leaf, unix.AT_REMOVEDIR) != nil {
			return errUnavailable
		}
	}
	for leaf, want := range files {
		got, err := haagentfs.ReadFile(dir, leaf, 16<<10)
		if err != nil {
			return err
		}
		if mode != complete && got == nil {
			continue
		}
		if !bytes.Equal(got, want) || unix.Unlinkat(dir, leaf, 0) != nil {
			return errUnavailable
		}
	}
	if unix.Fsync(dir) != nil || !haagentfs.SameDir(base, dir, w.pending()) {
		return errUnavailable
	}
	if err := unix.Unlinkat(base, w.pending(), unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return unix.Fsync(base)
}
