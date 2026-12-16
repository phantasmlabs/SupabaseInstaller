package hatruststore

import (
	"errors"
	"slices"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

const pgDir = "postgres"

// Never follow a substituted subdirectory, even when the replacement has
// the expected filenames and permissions. Pin both inodes in the owner record.
func openPostgres(dir int, owner []byte, create bool) (int, []byte, error) {
	pg, err := haagentfs.PrivateDir(dir, pgDir, create)
	if err != nil {
		return -1, nil, err
	}
	record, err := ownerRecord(dir, pg, owner)
	if err != nil {
		unix.Close(pg)
		return -1, nil, err
	}
	return pg, record, nil
}

// An interrupted install can leave either empty directory before the owner
// record is published. Cancellation must never remove unclaimed directories.
func unclaimedEmpty(dir int) bool {
	names, err := haagentfs.Names(dir, 1)
	if err != nil || len(names) == 0 {
		return err == nil
	}
	if names[0] != pgDir {
		return false
	}
	pg, err := haagentfs.PrivateDir(dir, pgDir, false)
	if err != nil {
		return false
	}
	defer unix.Close(pg)
	names, err = haagentfs.Names(pg, 0)
	return err == nil && len(names) == 0
}

// A removal that already deleted the nested directory can safely resume.
func resumePostgres(dir int, owner, expected []byte, removing bool) (int, error) {
	if len(owner) == len(expected) {
		return -1, nil
	}
	pg, proof, err := openPostgres(dir, expected, false)
	if removing && errors.Is(err, unix.ENOENT) {
		return -1, nil
	}
	if err != nil {
		return -1, err
	}
	if !slices.Equal(proof, owner) {
		unix.Close(pg)
		return -1, errUnavailable
	}
	return pg, nil
}

// Validate both directories before altering either. An interrupted install or
// remove can leave a subset, but a different name or link is never ours.
func entries(dir, pg int) ([]string, error) {
	names, err := haagentfs.Names(dir, len(contracts.HATrustFiles)+1)
	if err != nil {
		return nil, err
	}
	if pg >= 0 {
		if !haagentfs.SameDir(dir, pg, pgDir) || !slices.Contains(names, pgDir) {
			return nil, errUnavailable
		}
		names = slices.DeleteFunc(names, func(name string) bool { return name == pgDir })
	}
	if !regularFiles(dir, names, contracts.HATrustFiles[:]) {
		return nil, errUnavailable
	}
	if pg >= 0 {
		leaves, err := haagentfs.Names(pg, len(contracts.HAPostgresTrustFiles))
		if err != nil || !regularFiles(pg, leaves, contracts.HAPostgresTrustFiles[:]) {
			return nil, errUnavailable
		}
		names = append(names, leaves...)
	}
	return names, nil
}

func regularFiles(dir int, names, allowed []string) bool {
	for _, name := range names {
		var st unix.Stat_t
		if !slices.Contains(allowed, name) ||
			unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || !haagentfs.Regular(&st) {
			return false
		}
	}
	return true
}

func fileDir(dir, pg int, name string) int {
	if slices.Contains(contracts.HAPostgresTrustFiles[:], name) {
		return pg
	}
	return dir
}

func removeDir(base, dir, pg int, name string) error {
	names, err := entries(dir, pg)
	if err != nil || !haagentfs.SameDir(base, dir, name) {
		return errUnavailable
	}
	for _, leaf := range names {
		if err := unix.Unlinkat(fileDir(dir, pg, leaf), leaf, 0); err != nil {
			return err
		}
	}
	if pg >= 0 {
		if unix.Fsync(pg) != nil || !haagentfs.SameDir(dir, pg, pgDir) || unix.Unlinkat(dir, pgDir, unix.AT_REMOVEDIR) != nil {
			return errUnavailable
		}
	}
	if err := unix.Fsync(dir); err != nil || !haagentfs.SameDir(base, dir, name) {
		return errUnavailable
	}
	if err := unix.Unlinkat(base, name, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return unix.Fsync(base)
}
