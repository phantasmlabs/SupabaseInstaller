package main

import (
	"encoding/binary"
	"os"

	"golang.org/x/sys/unix"
)

// systemd can project root-owned credentials to a DynamicUser via a named
// POSIX ACL. In that case the group bits are the mask, not a group grant.
// Match the complete Linux v2 ACL, including the empty owning group and other.
func serviceACL(data []byte, uid uint32, access uint16) bool {
	const none = ^uint32(0)
	if uid == 0 || uid == none || len(data) != 4+5*8 || binary.LittleEndian.Uint32(data) != 2 {
		return false
	}
	for i, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{{1, access, none}, {2, access, uid}, {4, 0, none}, {16, access, none}, {32, 0, none}} {
		b := data[4+i*8:]
		if binary.LittleEndian.Uint16(b) != entry.tag || binary.LittleEndian.Uint16(b[2:]) != entry.perm ||
			binary.LittleEndian.Uint32(b[4:]) != entry.id {
			return false
		}
	}
	return true
}

func restrictedProjection(fd int, info *unix.Stat_t, uid uint32, access uint16) bool {
	var fs unix.Statfs_t
	const required = unix.ST_RDONLY | unix.ST_NOSUID | unix.ST_NOEXEC | unix.ST_NODEV
	if info.Uid != 0 || info.Gid != 0 || info.Mode&07777 != uint32(access<<6|access<<3) ||
		unix.Fstatfs(fd, &fs) != nil || fs.Type != unix.TMPFS_MAGIC || fs.Flags&required != required {
		return false
	}
	var acl [4 + 5*8]byte
	n, err := unix.Fgetxattr(fd, "system.posix_acl_access", acl[:])
	return err == nil && n == len(acl) && serviceACL(acl[:], uid, access)
}

func openStagingCredential(directory string) (*os.File, error) {
	const flags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	dir, err := unix.Open(directory, flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, errStaging
	}
	defer unix.Close(dir)
	fd, err := unix.Openat(dir, "upgrade-key", flags|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, errStaging
	}
	var parent, key unix.Stat_t
	uid := uint32(os.Geteuid())
	if unix.Fstat(dir, &parent) != nil || unix.Fstat(fd, &key) != nil ||
		key.Mode&unix.S_IFMT != unix.S_IFREG || key.Nlink != 1 || key.Dev != parent.Dev ||
		key.Size < 1 || key.Size > 128 || (key.Uid != uid && key.Uid != 0) ||
		(key.Mode&0077 != 0 && !(restrictedProjection(dir, &parent, uid, 5) && restrictedProjection(fd, &key, uid, 4))) {
		unix.Close(fd)
		return nil, errStaging
	}
	// Use the inode we checked. Never reopen the path or fall back to stdin.
	return os.NewFile(uintptr(fd), directory+"/upgrade-key"), nil
}
