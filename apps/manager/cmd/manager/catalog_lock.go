package main

import (
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
)

// Keep the original lock path so an older Manager cannot open the same catalog.
func lockCatalog(database string) (*os.File, error) {

	if err := os.MkdirAll(filepath.Dir(database), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(database+".worker.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
