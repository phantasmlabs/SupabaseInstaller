package haagentfs

import "golang.org/x/sys/unix"

func publishExclusive(dir int, from string, target int, to string) error {
	return unix.Renameat2(dir, from, target, to, unix.RENAME_NOREPLACE)
}
