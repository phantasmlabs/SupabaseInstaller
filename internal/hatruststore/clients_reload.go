package hatruststore

import (
	"bytes"
	"context"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// Client files are private runtime copies, never the immutable installation.
// A partial write can only be resumed along the same authorized adjacent step.
var clientFiles = []string{"server-ca.crt", "client.crt", "client.key"}

func ReloadClients(ctx context.Context, root, runtime string, pair contracts.HATrustRotationRequest, from, to ReloadPhase, reload func(context.Context) error) error {
	if !adjacentReload(from, to) || reload == nil {
		return errUnavailable
	}
	old := map[string][]byte{}
	defer func() {
		for _, v := range old {
			clear(v)
		}
	}()
	if err := WithReloadFiles(ctx, root, pair, from, func(files map[string][]byte) error {
		for _, name := range clientFiles {
			old[name] = bytes.Clone(files[name])
		}
		return nil
	}); err != nil {
		return err
	}
	attempted := false
	err := WithReloadFiles(ctx, root, pair, to, func(files map[string][]byte) error {
		base, err := haagentfs.OpenRoot(runtime)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(base)
		dir, err := haagentfs.PrivateDir(base, "tls", false)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(dir)
		if haagentfs.Lock(ctx, dir) != nil {
			return errUnavailable
		}
		check := func(allowOld bool) bool {
			if ctx.Err() != nil || !haagentfs.SameDir(base, dir, "tls") {
				return false
			}
			for _, name := range clientFiles {
				raw, err := haagentfs.ReadFile(dir, name, 64<<10)
				ok := err == nil && len(raw) > 0 && (bytes.Equal(raw, files[name]) || allowOld && bytes.Equal(raw, old[name]))
				clear(raw)
				if !ok {
					return false
				}
			}
			return true
		}
		if !check(true) {
			return errUnavailable
		}
		attempted = true
		for _, name := range clientFiles {
			raw, err := haagentfs.ReadFile(dir, name, 64<<10)
			ok := ctx.Err() == nil && err == nil && (bytes.Equal(raw, files[name]) || replacePGFile(dir, name, old[name], files[name]))
			clear(raw)
			if !ok {
				return ErrPostgresUnconfirmed
			}
		}
		if unix.Fsync(dir) != nil || !check(false) || reload(ctx) != nil || !check(false) {
			return ErrPostgresUnconfirmed
		}
		return nil
	})
	if err != nil && attempted {
		return ErrPostgresUnconfirmed
	}
	return err
}
