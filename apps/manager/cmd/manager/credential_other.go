//go:build !linux

package main

import "os"

// The systemd staging mode is available only on the Linux Installer host.
func openStagingCredential(string) (*os.File, error) { return nil, errStaging }
