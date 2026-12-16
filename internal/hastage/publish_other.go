//go:build !linux && !darwin

package hastage

import "golang.org/x/sys/unix"

func publishExclusive(dir int, from, to string) error {
	if err := unix.Linkat(dir, from, dir, to, 0); err != nil {
		return err
	}
	return unix.Unlinkat(dir, from, 0)
}
