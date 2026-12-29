// Package hastage stores one secret-free configuration per node and placement
// attempt. It has no access to a deployment backend or container runtime.
package hastage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
)

var errConflict = errors.New("HA stage unavailable or changed")

const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// Apply never accepts a destination filename. All operations below the
// configured root use directory descriptors and single, validated leaf names.
func Apply(ctx context.Context, root string, req contracts.HAStageRequest) (result error) {
	data, err := req.CheckedArtifact(time.Now())
	if err != nil || !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root || ctx.Err() != nil {
		return errConflict
	}
	if req.Action == "probe" {
		return nil
	}
	dir, err := openDir(root, ".ha-stage-"+req.Prepare.NodeID, req.Action != "check")
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	// Lock the directory itself across processes. No per-attempt lock file
	// needs creating during check, or deleting while another caller waits.
	for {
		err := unix.Flock(dir, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	if ctx.Err() != nil || (req.Action != "discard" && !req.Prepare.ValidAt(time.Now())) {
		return errConflict
	}
	base := req.Prepare.ReservationID + "-" + req.AttemptID
	name, marker := base+".json", base+".discarded"
	proof := cancellationProof(req)
	if req.Action != "check" {
		defer func() {
			if result == nil && ctx.Err() == nil {
				sweepExpired(dir, req.Prepare.NodeID, marker, time.Now())
			}
		}()
	}
	previous, err := readFile(dir, marker)
	discarded := previous != nil
	if err != nil || discarded && (req.Action != "discard" || !bytes.Equal(previous, proof)) {
		return errConflict
	}
	current, err := readFile(dir, name)
	if err != nil {
		return err
	}
	exists := current != nil
	if exists && req.Action != "discard" && !bytes.Equal(current, data) {
		return errConflict
	}
	switch req.Action {
	case "stage":
		if exists {
			return unix.Fsync(dir)
		}
		return publish(dir, name, data)
	case "check":
		if !exists {
			return errConflict
		}
		return nil
	case "discard":
		if exists && !ownsArtifact(req, current) {
			return errConflict
		}
		// Persist cancellation before removing any data, even when discard
		// overtook the first stage. Retries after a crash finish the unlink.
		expired := !time.Now().Before(req.Prepare.ExpiresAt)
		if !discarded && !expired {
			if err := publish(dir, marker, proof); err != nil {
				return err
			}
		}
		if exists {
			if err := unix.Unlinkat(dir, name, 0); err != nil {
				return err
			}
		}
		if expired && discarded {
			if err := unix.Unlinkat(dir, marker, 0); err != nil {
				return err
			}
		}
		return unix.Fsync(dir)
	}
	return errConflict
}

func ownsArtifact(req contracts.HAStageRequest, data []byte) bool {
	sum := sha256.Sum256(data)
	var stored struct {
		contracts.HAPrepareRequest
		AttemptID string `json:"attemptId"`
	}
	p := req.Prepare
	return hex.EncodeToString(sum[:]) == req.SHA256 && json.Unmarshal(data, &stored) == nil &&
		stored.NodeID == p.NodeID && stored.Generation == p.Generation && stored.Seat == p.Seat &&
		stored.AttemptID == req.AttemptID && stored.ReservationID == p.ReservationID && stored.ExpiresAt.Equal(p.ExpiresAt)
}

func openDir(root, name string, create bool) (int, error) {
	parent, err := unix.Open(root, directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(parent)
	if create {
		if err := unix.Mkdirat(parent, name, 0700); err == nil {
			if err := unix.Fsync(parent); err != nil {
				return -1, err
			}
		} else if !errors.Is(err, unix.EEXIST) {
			return -1, err
		}
	}
	dir, err := unix.Openat(parent, name, directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if unix.Fstat(dir, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
		unix.Close(dir)
		return -1, errConflict
	}
	return dir, nil
}

// Only a missing leaf is an empty slot. Refuse symlinks, devices, hard links
// and any file with unexpected permissions.
func readFile(dir int, name string) ([]byte, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != 0600 ||
		st.Nlink != 1 || int(st.Uid) != os.Geteuid() || st.Size < 1 || st.Size > 64<<10 {
		return nil, errConflict
	}
	got, err := io.ReadAll(io.LimitReader(f, st.Size+1))
	if err != nil || int64(len(got)) != st.Size {
		return nil, errConflict
	}
	return got, nil
}

// Atomically publish the fully synced file without replacing an existing
// destination, even if another writer ignores our lock.
func publish(dir int, name string, data []byte) error {
	temp := ".tmp-" + rand.Text()
	fd, err := unix.Openat(dir, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), temp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = publishExclusive(dir, temp, name)
	}
	if err != nil {
		_ = unix.Unlinkat(dir, temp, 0)
		return err
	}
	return unix.Fsync(dir)
}
