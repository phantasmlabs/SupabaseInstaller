package hastage

import "golang.org/x/sys/unix"

func publishExclusive(dir int, from, to string) error {
	return unix.Renameat2(dir, from, dir, to, unix.RENAME_NOREPLACE)
}
