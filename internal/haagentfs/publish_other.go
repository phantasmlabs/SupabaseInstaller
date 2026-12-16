//go:build !linux && !darwin

package haagentfs

// Never use a replacing rename on hosts without exclusive directory publish.
func publishExclusive(int, string, int, string) error { return errUnavailable }
