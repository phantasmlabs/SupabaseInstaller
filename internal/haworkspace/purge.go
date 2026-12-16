package haworkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"regexp"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// Purge serializes both phases with DCS start. The immutable intent permanently
// fences reuse even if the process dies after removing just one volume.
func Purge(ctx context.Context, root string, q contracts.HAPurgeRequest, image, standby string, volumes func(claimed, resume, remove bool) error) error {
	w := q.Workspace
	if !q.Valid() || volumes == nil {
		return errUnavailable
	}
	parent, e := haagentfs.OpenRoot(root)
	if e != nil {
		return errUnavailable
	}
	defer unix.Close(parent)
	node := ".ha-work-" + w.NodeID
	base, e := haagentfs.PrivateDir(parent, node, false)
	if e != nil {
		return errUnavailable
	}
	defer unix.Close(base)
	if haagentfs.Lock(ctx, base) != nil || !haagentfs.SameDir(parent, base, node) || ctx.Err() != nil {
		return errUnavailable
	}
	remove := q.Action == "purge"
	q.Action = "purge"
	body, e := json.Marshal(q)
	if e != nil {
		return errUnavailable
	}
	digest := sha256.Sum256(body)
	read := func(s string) ([]byte, error) { return haagentfs.ReadFile(base, w.ID+s, 64) }
	intent, e := read(".purge")
	if e != nil || intent != nil && !bytes.Equal(intent, digest[:]) {
		return errUnavailable
	}
	done, e := read(".purged")
	if e != nil {
		return errUnavailable
	}
	if done != nil {
		if intent == nil || !bytes.Equal(done, intent) {
			return errUnavailable
		}
		return unix.Fsync(base)
	}
	stopped, e := read(".dcs-" + q.RunID + ".stopped")
	proof := sha256.Sum256(append([]byte("supabase-manager/dcs/v1\x00"+q.RunID+"\x00"), binding(w)...))
	if e != nil || !bytes.Equal(stopped, proof[:]) || haagentfs.DCSInUse(base, w.ID) {
		return errUnavailable
	}
	if p, e := read(".replacement"); e != nil || p != nil {
		return errUnavailable
	}
	if p, e := read(".primary"); e != nil || p != nil {
		return errUnavailable
	}
	record, e := haagentfs.ReadFile(base, w.ID+".binding", 256)
	var l layout
	if e != nil || !l.decode(record, binding(w)) {
		return errUnavailable
	}
	owner, e := read(".dcs-owner")
	expected := sha256.Sum256(record)
	if e != nil || !bytes.Equal(owner, expected[:]) {
		return errUnavailable
	}
	dir, e := haagentfs.PrivateDir(base, w.ID, false)
	if e != nil {
		return errUnavailable
	}
	defer unix.Close(dir)
	files, e := w.Files()
	if e != nil || !sameInode(base, dir, l.Inode) || l.inspect(dir, files, dcsActive) != nil {
		return errUnavailable
	}
	etcd, e := haagentfs.PrivateDir(dir, "etcd", false)
	if e != nil {
		return errUnavailable
	}
	defer unix.Close(etcd)
	if !sameInode(dir, etcd, l.Children[2]) || walkMember(ctx, etcd, "", false) != nil {
		return errUnavailable
	}
	seed, e := read(".pgseed")
	if e != nil {
		return errUnavailable
	}
	replica, e := read(".pgstandby")
	if e != nil {
		return errUnavailable
	}
	if w.Seat == "A" {
		expected := sha256.Sum256(append(binding(w), []byte(q.SeedID+"\x00"+image)...))
		if replica != nil || image == "" || !bytes.Equal(seed, expected[:]) {
			return errUnavailable
		}
	} else if seed != nil || replica != nil && (len(replica) != 64 || string(replica) != standby) {
		return errUnavailable
	}
	claimed := seed != nil || replica != nil
	if volumes(claimed, intent != nil, false) != nil || ctx.Err() != nil {
		return errUnavailable
	}
	if !remove {
		return nil
	}
	if intent == nil && haagentfs.PublishFile(base, base, w.ID+".purge", digest[:]) != nil {
		return errUnavailable
	}
	if unix.Fsync(base) != nil || volumes(claimed, true, true) != nil || !haagentfs.SameDir(base, dir, w.ID) || !haagentfs.SameDir(dir, etcd, "etcd") || walkMember(ctx, etcd, "", true) != nil || ctx.Err() != nil {
		return errUnavailable
	}
	if haagentfs.PublishFile(base, base, w.ID+".purged", digest[:]) != nil {
		return errUnavailable
	}
	return unix.Fsync(base)
}

var (
	memberSnap = regexp.MustCompile(`^[0-9a-f]{16}-[0-9a-f]{16}\.snap$`)
	memberWAL  = regexp.MustCompile(`^[0-9a-f]{16}-[0-9a-f]{16}\.wal$`)
)

// Only accept the known etcd member tree. Never follow symlinks or recurse
// through arbitrary directories supplied by a caller.
func walkMember(ctx context.Context, dir int, path string, remove bool) error {
	names, e := haagentfs.Names(dir, 65536)
	if e != nil {
		return errUnavailable
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return errUnavailable
		}
		switch path + name {
		case "member", "member/wal", "member/snap":
			child, e := haagentfs.PrivateDir(dir, name, false)
			if e != nil {
				return errUnavailable
			}
			_, e = inode(dir, child)
			ok := e == nil && walkMember(ctx, child, path+name+"/", remove) == nil && haagentfs.SameDir(dir, child, name)
			unix.Close(child)
			if !ok || remove && unix.Unlinkat(dir, name, unix.AT_REMOVEDIR) != nil {
				return errUnavailable
			}
		default:
			valid := path == "member/snap/" && (name == "db" || memberSnap.MatchString(name)) ||
				path == "member/wal/" && (memberWAL.MatchString(name) || name == "0.tmp" || name == "1.tmp")
			var st unix.Stat_t
			if !valid || unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || !haagentfs.Regular(&st) || remove && unix.Unlinkat(dir, name, 0) != nil {
				return errUnavailable
			}
		}
	}
	if remove {
		return unix.Fsync(dir)
	}
	return nil
}
