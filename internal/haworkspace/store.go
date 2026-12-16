// Package haworkspace prepares immutable per-operation configuration and
// empty storage directories. It never initializes or starts a database.
package haworkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

var errUnavailable = errors.New("HA workspace unavailable")

// Apply runs only after the mTLS endpoint matches the node and generation.
// Neither filesystem errors nor the contents of any files leave this package.
func Apply(ctx context.Context, root string, r contracts.HAWorkspaceRequest) error {
	if ctx.Err() != nil || !r.Valid() {
		return errUnavailable
	}
	parent, err := haagentfs.OpenRoot(root)
	if err != nil {
		return errUnavailable
	}
	defer unix.Close(parent)
	node := ".ha-work-" + r.NodeID
	base, err := haagentfs.PrivateDir(parent, node, r.Action == "prepare" || r.Action == "remove")
	if err != nil {
		if r.Action == "probe" && errors.Is(err, unix.ENOENT) {
			return nil
		}
		return errUnavailable
	}
	defer unix.Close(base)
	if r.Action == "probe" {
		return nil
	}
	if haagentfs.Lock(ctx, base) != nil || ctx.Err() != nil || !haagentfs.SameDir(parent, base, node) ||
		applyLocked(ctx, base, r, complete) != nil {
		return errUnavailable
	}
	return nil
}

func binding(r contracts.HAWorkspaceRequest) []byte {
	r.Action = ""
	raw, err := json.Marshal(r)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(append([]byte("supabase-manager/ha-workspace/v1\x00"), raw...))
	return sum[:]
}

func applyLocked(ctx context.Context, base int, r contracts.HAWorkspaceRequest, expected phase) error {
	intent, e := haagentfs.ReadFile(base, r.ID+".purge", sha256.Size)
	if e != nil {
		return errUnavailable
	}
	if intent != nil {
		done, e := haagentfs.ReadFile(base, r.ID+".purged", sha256.Size)
		if r.Action != "remove" || e != nil || len(intent) != sha256.Size || !bytes.Equal(intent, done) {
			return errUnavailable
		}
	}
	if r.Action == "remove" {
		seed, err := haagentfs.ReadFile(base, r.ID+".pgseed", sha256.Size)
		if err != nil || seed != nil && intent == nil || haagentfs.DCSInUse(base, r.ID) {
			return errUnavailable
		}
	}
	proof := binding(r)
	bound, removed := r.ID+".binding", r.ID+".removed"
	marker, err := haagentfs.ReadFile(base, removed, sha256.Size)
	if proof == nil || err != nil || marker != nil && (r.Action != "remove" || !bytes.Equal(marker, proof)) {
		return errUnavailable
	}
	files, err := r.Files()
	if err != nil {
		return err
	}
	record, err := haagentfs.ReadFile(base, bound, 256)
	if err != nil {
		return err
	}
	var w layout
	if record == nil {
		// An existing public directory without a receipt is never ours.
		var st unix.Stat_t
		if !errors.Is(unix.Fstatat(base, r.ID, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) {
			return errUnavailable
		}
		switch r.Action {
		case "check":
			return errUnavailable
		case "remove":
			return markRemoved(base, removed, proof, marker)
		case "prepare":
			if err := w.create(base, bound, proof); err != nil {
				return err
			}
		default:
			return errUnavailable
		}
	} else if !w.decode(record, proof) {
		return errUnavailable
	}

	// Only one name can refer to this operation. The private name is used
	// before publication and again after a successful removal preflight.
	name, dir := "", -1
	for _, candidate := range []string{r.ID, w.pending()} {
		fd, err := haagentfs.PrivateDir(base, candidate, false)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		if dir >= 0 || !sameInode(base, fd, w.Inode) {
			return errUnavailable
		}
		name, dir = candidate, fd
	}
	if ctx.Err() != nil {
		return errUnavailable
	}
	switch r.Action {
	case "prepare", "check":
		if name == r.ID {
			if err := w.inspect(dir, files, expected); err != nil || !haagentfs.SameDir(base, dir, name) {
				return errUnavailable
			}
			if r.Action == "prepare" {
				return unix.Fsync(base)
			}
			return nil
		}
		if r.Action != "prepare" || dir < 0 || w.inspect(dir, files, building) != nil {
			return errUnavailable
		}
		for leaf, expected := range files {
			raw, err := haagentfs.ReadFile(dir, leaf, 16<<10)
			if err != nil || ctx.Err() != nil || raw != nil && !bytes.Equal(raw, expected) {
				return errUnavailable
			}
			if raw == nil {
				if err := haagentfs.PublishFile(base, dir, leaf, expected); err != nil {
					return err
				}
			}
		}
		if unix.Fsync(dir) != nil || w.inspect(dir, files, complete) != nil ||
			ctx.Err() != nil || !haagentfs.SameDir(base, dir, name) {
			return errUnavailable
		}
		if err := haagentfs.PublishExclusive(base, name, base, r.ID); err != nil {
			return err
		}
		return unix.Fsync(base)
	case "remove":
		if dir < 0 && marker == nil {
			return errUnavailable
		}
		// A stopped member may still own a populated data directory.
		// Reject removal before writing a tombstone that would block restarts.
		if name == r.ID && w.inspect(dir, files, complete) != nil {
			return errUnavailable
		}
		if err := markRemoved(base, removed, proof, marker); err != nil {
			return err
		}
		if dir >= 0 {
			mode := building
			if name == r.ID {
				mode = complete
			} else if marker != nil {
				mode = cleaning
			}
			if w.inspect(dir, files, mode) != nil || !haagentfs.SameDir(base, dir, name) {
				return errUnavailable
			}
			if name == r.ID {
				// A missing entry in a public workspace is always damage. Only
				// a validated, unpublished workspace may resume partial cleanup.
				if err := haagentfs.PublishExclusive(base, name, base, w.pending()); err != nil {
					return err
				}
			}
			if unix.Fsync(base) != nil || w.remove(base, dir, files, mode) != nil {
				return errUnavailable
			}
		}
		if err := unix.Unlinkat(base, bound, 0); err != nil {
			return err
		}
		return unix.Fsync(base)
	}
	return errUnavailable
}

func markRemoved(base int, name string, proof, marker []byte) error {
	if marker != nil {
		return unix.Fsync(base)
	}
	// A cancellation that overtakes prepare must also block later delivery.
	return haagentfs.PublishFile(base, base, name, proof)
}

// WithDCS verifies a prepared workspace under its delivery lock. The first
// start requires three empty directories. A subsequent operation may reuse
// only the original etcd inode authorized by that first start.
func WithDCS(ctx context.Context, root string, r contracts.HAWorkspaceRequest, action, opID string, fn func() error) error {
	if r.Action != "check" || !r.Valid() {
		return errUnavailable
	}
	return haagentfs.WithDCS(ctx, root, ".ha-work-"+r.NodeID, r.ID, action, opID, binding(r), func(base int, resume bool) error {
		ownerName := r.ID + ".dcs-owner"
		owner, err := haagentfs.ReadFile(base, ownerName, sha256.Size)
		if err != nil || resume && owner == nil {
			return errUnavailable
		}
		// The immutable binding includes the workspace proof, a random nonce,
		// and all four directory inodes. applyLocked verifies them against disk.
		receipt, err := haagentfs.ReadFile(base, r.ID+".binding", 256)
		if err != nil || receipt == nil {
			return errUnavailable
		}
		expected := sha256.Sum256(receipt)
		mode := complete
		if owner != nil {
			if !bytes.Equal(owner, expected[:]) {
				return errUnavailable
			}
			mode = dcsActive
		}
		if err := applyLocked(ctx, base, r, mode); err != nil {
			return err
		}
		if action == "start" && owner == nil {
			return haagentfs.PublishFile(base, base, ownerName, expected[:])
		}
		return nil
	}, fn)
}
