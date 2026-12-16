// Package hatruststore stores one immutable certificate set per Agent
// operation. No project metadata, runtime services or caller paths are used.
package hatruststore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

var errUnavailable = errors.New("HA trust files unavailable")

// Apply is called after the mTLS endpoint has matched the enrolled node and
// generation. Never propagate filesystem errors or material to the caller.
func Apply(ctx context.Context, root string, r contracts.HATrustRequest) error {
	if ctx.Err() != nil || !r.ValidAt(time.Now()) {
		return errUnavailable
	}
	parent, err := haagentfs.OpenRoot(root)
	if err != nil {
		return errUnavailable
	}
	defer unix.Close(parent)
	dir, err := haagentfs.PrivateDir(parent, ".ha-trust-"+r.NodeID, r.Action == "install" || r.Action == "remove")
	if err != nil {
		if r.Action == "probe" && errors.Is(err, unix.ENOENT) {
			return nil
		}
		return errUnavailable
	}
	defer unix.Close(dir)
	if r.Action == "probe" {
		return nil
	}
	// Lock the node directory across processes and recheck the deadline after
	// acquiring the lock. A check never creates directories or lock files.
	if haagentfs.Lock(ctx, dir) != nil || ctx.Err() != nil || !r.ValidAt(time.Now()) || applyLocked(ctx, dir, r) != nil {
		return errUnavailable
	}
	return nil
}

// Only the action and file bytes differ between install, check and remove.
// Bind all other values, including the digest, even for expired removals.
func binding(r contracts.HATrustRequest) []byte {
	h := sha256.New()
	fmt.Fprintf(h, "supabase-manager/ha-trust/v1\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s",
		r.ID, r.ServerID, r.Scope, r.ManifestSHA256, r.Seat, r.NodeID, r.Generation, r.SHA256, r.ExpiresAt.UTC().Format(time.RFC3339))
	return h.Sum(nil)
}

// Keep the directory identity outside the directory so a second operation's
// folder cannot be substituted during removal, even with identical filenames.
// A rename on the same filesystem preserves the inode.
func ownerRecord(base, dir int, proof []byte) ([]byte, error) {
	var a, b unix.Stat_t
	if unix.Fstat(base, &a) != nil || unix.Fstat(dir, &b) != nil || a.Dev != b.Dev {
		return nil, errUnavailable
	}
	return binary.BigEndian.AppendUint64(proof, uint64(b.Ino)), nil
}

func applyLocked(ctx context.Context, base int, r contracts.HATrustRequest) error {
	return inspectLocked(ctx, base, r, nil)
}

// A check may inspect verified material before its buffers are cleared.
// The callback must not retain the supplied buffers beyond the call.
type inspectFiles func(map[string][]byte) error

func inspectLocked(ctx context.Context, base int, r contracts.HATrustRequest, inspect inspectFiles) error {
	if r.Action == "remove" && haagentfs.DCSInUse(base, r.ID) {
		return errUnavailable
	}
	bound, removed, pending := r.ID+".binding", r.ID+".removed", "."+r.ID+".pending"
	proof := binding(r)
	marker, err := haagentfs.ReadFile(base, removed, 4096)
	if err != nil || marker != nil && (r.Action != "remove" || !bytes.Equal(marker, proof)) {
		return errUnavailable
	}
	owner, err := haagentfs.ReadFile(base, bound, 4096)
	if err != nil || owner != nil && (len(owner) != len(proof)+8 && len(owner) != len(proof)+16 || !bytes.HasPrefix(owner, proof)) {
		return errUnavailable
	}

	// An unpublished directory can survive an interrupted install. Refuse
	// unclaimed directories and never merge two different copies.
	name, current, pg := "", -1, -1
	for _, candidate := range []string{r.ID, pending} {
		fd, err := haagentfs.PrivateDir(base, candidate, false)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		if owner == nil && candidate == pending && r.Action == "remove" {
			// A crash before publishing ownership cannot leave any keys.
			// Leave this empty, unclaimed directory untouched.
			if unclaimedEmpty(fd) {
				continue
			}
		}
		expected, err := ownerRecord(base, fd, proof)
		if err != nil || !bytes.HasPrefix(owner, expected) || current >= 0 {
			return errUnavailable
		}
		pg, err = resumePostgres(fd, owner, expected, r.Action == "remove" && marker != nil)
		if err != nil {
			return err
		}
		if pg >= 0 {
			defer unix.Close(pg)
		}
		name, current = candidate, fd
	}
	switch r.Action {
	case "remove":
		// Persist the cancellation even if removal outran install. A process
		// restart can then finish interrupted cleanup without permitting replay.
		if marker == nil {
			if err := haagentfs.PublishFile(base, base, removed, proof); err != nil {
				return err
			}
		} else if err := unix.Fsync(base); err != nil {
			return err
		}
		if current >= 0 {
			if err := removeDir(base, current, pg, name); err != nil {
				return err
			}
		}
		if owner != nil {
			if err := unix.Unlinkat(base, bound, 0); err != nil {
				return err
			}
		}
		return unix.Fsync(base)
	case "check":
		if name != r.ID {
			return errUnavailable
		}
		return verify(current, pg, r, inspect)
	case "install":
		if name == r.ID {
			if err := verify(current, pg, r, nil); err != nil {
				return err
			}
			return unix.Fsync(base)
		}
		// Persist the ownership proof before creating any credential file.
		// Only this operation may resume a partially written directory.
		if current < 0 {
			if owner != nil || unix.Mkdirat(base, pending, 0700) != nil {
				return errUnavailable
			}
			current, err = haagentfs.PrivateDir(base, pending, false)
			if err != nil {
				return err
			}
			defer unix.Close(current)
			record, err := ownerRecord(base, current, proof)
			if err != nil {
				return err
			}
			if len(r.Files) > len(contracts.HATrustFiles) {
				pg, record, err = openPostgres(current, record, true)
				if err != nil {
					return err
				}
				defer unix.Close(pg)
			}
			if err := haagentfs.PublishFile(base, base, bound, record); err != nil {
				return err
			}
		} else if err := unix.Fsync(base); err != nil {
			return err
		}
		if err := populate(ctx, current, pg, r); err != nil {
			return err
		}
		if ctx.Err() != nil || !time.Now().Before(r.ExpiresAt) || !haagentfs.SameDir(base, current, pending) {
			return errUnavailable
		}
		if err := haagentfs.PublishExclusive(base, pending, base, r.ID); err != nil {
			return err
		}
		return unix.Fsync(base)
	}
	return errUnavailable
}

func populate(ctx context.Context, dir, pg int, r contracts.HATrustRequest) error {
	if _, err := entries(dir, pg); err != nil {
		return err
	}
	for _, name := range contracts.HATrustFileNames(len(r.Files)) {
		if ctx.Err() != nil {
			return errUnavailable
		}
		raw, err := haagentfs.ReadFile(fileDir(dir, pg, name), name, 4096)
		if err != nil {
			return err
		}
		if raw == nil {
			if err := haagentfs.WriteNew(fileDir(dir, pg, name), name, r.Files[name]); err != nil {
				return err
			}
		} else {
			same := bytes.Equal(raw, r.Files[name])
			clear(raw)
			if !same {
				return errUnavailable
			}
		}
	}
	if pg >= 0 && unix.Fsync(pg) != nil {
		return errUnavailable
	}
	if err := unix.Fsync(dir); err != nil {
		return err
	}
	return verify(dir, pg, r, nil)
}

func verify(dir, pg int, r contracts.HATrustRequest, inspect inspectFiles) error {
	names, err := entries(dir, pg)
	count := len(contracts.HATrustFiles)
	if pg >= 0 {
		count += len(contracts.HAPostgresTrustFiles)
	}
	if err != nil || len(names) != count {
		return errUnavailable
	}
	files := make(map[string][]byte, len(names))
	for _, name := range names {
		raw, err := haagentfs.ReadFile(fileDir(dir, pg, name), name, 4096)
		if err != nil || raw == nil {
			return errUnavailable
		}
		defer clear(raw)
		files[name] = raw
	}
	if !r.VerifyFiles(files, time.Now()) {
		return errUnavailable
	}
	if inspect != nil {
		return inspect(files)
	}
	return nil
}

// WithDCS keeps the delivered identity pinned until the matching runtime
// stops. Stopping after expiry never reads or reactivates the old keys.
func WithDCS(ctx context.Context, root string, r contracts.HATrustRequest, action, opID string, fn func() error) error {
	if r.Action != "check" {
		return errUnavailable
	}
	if action == "stop" {
		r.Action = "remove"
	}
	if !r.ValidAt(time.Now()) {
		return errUnavailable
	}
	return haagentfs.WithDCS(ctx, root, ".ha-trust-"+r.NodeID, r.ID, action, opID, binding(r), func(base int, _ bool) error {
		if !r.ValidAt(time.Now()) {
			return errUnavailable
		}
		return applyLocked(ctx, base, r)
	}, fn)
}
