package haagentfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"regexp"

	"golang.org/x/sys/unix"
)

var opIDPattern = regexp.MustCompile("^[0-9a-f]{32}$")

// DCSInUse must be checked under the same node lock as the removal itself.
// Corrupt or unreadable pins also forbid cleanup.
func DCSInUse(base int, id string) bool {
	pin, err := ReadFile(base, id+".dcs", sha256.Size)
	return err != nil || pin != nil
}

// WithDCS holds the delivery lock through the runtime operation. A start
// persists its pin before the callback: lost replies and process crashes
// require a matching stop, even if no container can be found on retry.
// verify receives true only when the existing pin belongs to this operation.
func WithDCS(ctx context.Context, root, node, id, action, opID string, binding []byte, verify func(int, bool) error, fn func() error) error {
	if ctx.Err() != nil || !opIDPattern.MatchString(id) || !opIDPattern.MatchString(opID) || len(binding) != sha256.Size || fn == nil || verify == nil {
		return errUnavailable
	}
	switch action {
	case "probe", "start", "check", "stop":
	default:
		return errUnavailable
	}
	parent, err := OpenRoot(root)
	if err != nil {
		return errUnavailable
	}
	defer unix.Close(parent)
	base, err := PrivateDir(parent, node, action == "stop")
	if err != nil {
		return errUnavailable
	}
	defer unix.Close(base)
	if Lock(ctx, base) != nil || ctx.Err() != nil || !SameDir(parent, base, node) {
		return errUnavailable
	}

	if action == "stop" {
		// A lost start response must not allow etcd shutdown while Patroni may run.
		if pin, err := ReadFile(base, id+".primary", sha256.Size); err != nil || pin != nil {
			return errUnavailable
		}
	}
	return withPin(ctx, base, id, "dcs", action, opID, binding, func() bool { return SameDir(parent, base, node) }, verify, fn)
}

// WithPrimary serializes the primary pin under the workspace lock. For
// non-stop operations the caller already holds that lock via WithDCS.
func WithPrimary(ctx context.Context, root, node, id, action, opID string, binding []byte, fn func() error) error {
	if !opIDPattern.MatchString(id) || !opIDPattern.MatchString(opID) || len(binding) != sha256.Size || ctx.Err() != nil || fn == nil {
		return errUnavailable
	}
	parent, err := OpenRoot(root)
	if err != nil {
		return errUnavailable
	}
	defer unix.Close(parent)
	base, err := PrivateDir(parent, node, false)
	if err != nil {
		return errUnavailable
	}
	defer unix.Close(base)
	if action == "stop" && Lock(ctx, base) != nil {
		return errUnavailable
	}
	if !SameDir(parent, base, node) || ctx.Err() != nil {
		return errUnavailable
	}
	if pin, err := ReadFile(base, id+".replacement", 64); err != nil || pin != nil {
		return errUnavailable
	}
	if action == "stop" {
		if pin, err := ReadFile(base, id+".app", sha256.Size); err != nil || pin != nil {
			return errUnavailable
		}
		if pin, err := ReadFile(base, id+".writer", sha256.Size); err != nil || pin != nil {
			return errUnavailable
		}
	}
	return withPin(ctx, base, id, "primary", action, opID, binding, func() bool { return SameDir(parent, base, node) }, func(int, bool) error { return nil }, fn)
}
func withPin(ctx context.Context, base int, id, kind, action, opID string, binding []byte, same func() bool, verify func(int, bool) error, fn func() error) error {
	if action != "stop" && action != "probe" && action != "start" && action != "check" {
		return errUnavailable
	}
	pinName := id + "." + kind
	stoppedName := id + "." + kind + "-" + opID + ".stopped"
	proof := sha256.Sum256(append([]byte("supabase-manager/"+kind+"/v1\x00"+opID+"\x00"), binding...))
	stopped, err := ReadFile(base, stoppedName, sha256.Size)
	if err != nil || stopped != nil && (action != "stop" || !bytes.Equal(stopped, proof[:])) {
		return errUnavailable
	}
	pin, err := ReadFile(base, pinName, sha256.Size)
	if err != nil || pin != nil && !bytes.Equal(pin, proof[:]) {
		return errUnavailable
	}
	if action == "stop" {
		// Cancel an overtaken or interrupted start before releasing either mount.
		// Always repeat the runtime stop on retry, even if the files are gone.
		if stopped == nil && PublishFile(base, base, stoppedName, proof[:]) != nil {
			return errUnavailable
		}
		if unix.Fsync(base) != nil || ctx.Err() != nil {
			return errUnavailable
		}
		if err := fn(); err != nil {
			return err
		}
		if pin != nil && unix.Unlinkat(base, pinName, 0) != nil {
			return errUnavailable
		}
		return unix.Fsync(base)
	}
	if action == "check" && pin == nil || verify(base, pin != nil) != nil || ctx.Err() != nil || !same() {
		return errUnavailable
	}
	if action == "start" {
		if pin == nil && PublishFile(base, base, pinName, proof[:]) != nil {
			return errUnavailable
		}
		if unix.Fsync(base) != nil {
			return errUnavailable
		}
	}
	return fn()
}
