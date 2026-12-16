package dbbackup

import "golang.org/x/sys/unix"

func publishPoint(from, to string) error { return unix.RenamexNp(from, to, unix.RENAME_EXCL) }
