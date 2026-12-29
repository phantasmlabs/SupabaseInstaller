package haagentfs

import (
	"context"
	"crypto/sha256"

	"golang.org/x/sys/unix"
)

// WithWriter shares the workspace lock with PostgreSQL. Stop must also work
// after certificate expiry and when a start acknowledgement was lost.
func WithWriter(ctx context.Context, root, node, id, action, op string, binding []byte, fn func() error) error {
	return withService(ctx, root, node, id, "writer", action, op, binding, fn)
}
func WithApp(ctx context.Context, root, node, id, action, op string, binding []byte, fn func() error) error {
	return withService(ctx, root, node, id, "app", action, op, binding, fn)
}
func WithGateway(ctx context.Context, root, node, id, action, op string, binding []byte, fn func() error) error {
	return withService(ctx, root, node, id, "gateway", action, op, binding, fn)
}
func withService(ctx context.Context, root, node, id, kind, action, op string, binding []byte, fn func() error) error {
	if !opIDPattern.MatchString(id) || !opIDPattern.MatchString(op) || len(binding) != sha256.Size || ctx.Err() != nil || fn == nil {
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
	if ctx.Err() != nil || !SameDir(parent, base, node) {
		return errUnavailable
	}
	if kind == "app" && action == "stop" {
		if pin, err := ReadFile(base, id+".gateway", sha256.Size); err != nil || pin != nil {
			return errUnavailable
		}
	}
	if kind == "writer" && action == "stop" {
		if pin, err := ReadFile(base, id+".app", sha256.Size); err != nil || pin != nil {
			return errUnavailable
		}
	}
	return withPin(ctx, base, id, kind, action, op, binding, func() bool { return SameDir(parent, base, node) }, func(int, bool) error { return nil }, fn)
}
