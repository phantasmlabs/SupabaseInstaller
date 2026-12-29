package nodeapi

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"os"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
)

const writerHistory = ".writer-ingress"
const writerInitialized = ".writer-ingress.initialized"

// Keep one durable high-water mark per Agent. The directory must survive
// restarts along with the node identity. Its exclusive lock covers the entire
// serving lifetime, including the gap between listeners during a handoff.
type writerHistoryLock struct {
	parent, fd int
	pin        *writerPin
	revoked    bool
}

func (h *writerHistoryLock) close() {
	unix.Close(h.fd)
	unix.Close(h.parent)
}

// The record is the exact local authorization plus a checksum. The "check"
// request validated by parse forbids certificate files. Never regenerate a
// missing record inside an existing history directory.
func (h *writerHistoryLock) read() (*writerPin, bool, error) {
	marker, err := haagentfs.ReadFile(h.parent, writerInitialized, 2)
	if err != nil || string(marker) != "v1" || !haagentfs.SameDir(h.parent, h.fd, writerHistory) {
		return nil, false, hapgprimary.ErrWriterIngress
	}
	active, err := haagentfs.ReadFile(h.fd, "current", (16<<10)+sha256.Size)
	defer clear(active)
	if err != nil {
		return nil, false, err
	}
	revoked, err := haagentfs.ReadFile(h.fd, "revoked", (16<<10)+sha256.Size)
	defer clear(revoked)
	if err != nil || (active == nil) == (revoked == nil) {
		return nil, false, hapgprimary.ErrWriterIngress
	}
	data := active
	if data == nil {
		data = revoked
	}
	if len(data) <= sha256.Size {
		return nil, false, hapgprimary.ErrWriterIngress
	}
	raw := data[sha256.Size:]
	pin := &writerPin{hash: sha256.Sum256(raw)}
	if !bytes.Equal(pin.hash[:], data[:sha256.Size]) || json.Unmarshal(raw, &pin.cfg, json.RejectUnknownMembers(true)) != nil {
		return nil, false, hapgprimary.ErrWriterIngress
	}
	return pin, revoked != nil, nil
}

func (h *writerHistoryLock) valid() bool {
	pin, revoked, err := h.read()
	return err == nil && revoked == h.revoked && pin.hash == h.pin.hash
}

// A rename burns the old authorization without needing space for a new file.
// A crash after revocation cannot cause startup to reuse the old listener.
func (h *writerHistoryLock) revoke() error {
	if !h.valid() {
		return hapgprimary.ErrWriterIngress
	}
	if h.revoked {
		return nil
	}
	if unix.Renameat(h.fd, "current", h.fd, "revoked") != nil || unix.Fsync(h.fd) != nil {
		return hapgprimary.ErrWriterIngress
	}
	h.revoked = true
	return nil
}

func (h *writerHistoryLock) publish(pin *writerPin, raw []byte) error {
	if h.pin != nil && (!h.revoked || !h.canAdvance(pin, h.pin) || !h.valid()) {
		return hapgprimary.ErrWriterIngress
	}
	if !haagentfs.SameDir(h.parent, h.fd, writerHistory) || sha256.Sum256(raw) != pin.hash {
		return hapgprimary.ErrWriterIngress
	}
	tmp := ".pending-" + rand.Text()
	data := append(pin.hash[:], raw...)
	defer clear(data)
	if haagentfs.WriteNew(h.fd, tmp, data) != nil {
		return hapgprimary.ErrWriterIngress
	}
	// If interrupted between the renames, the proposed term is also burned.
	if unix.Renameat(h.fd, tmp, h.fd, "revoked") != nil {
		unix.Unlinkat(h.fd, tmp, 0)
		return hapgprimary.ErrWriterIngress
	}
	if unix.Renameat(h.fd, "revoked", h.fd, "current") != nil || unix.Fsync(h.fd) != nil {
		return hapgprimary.ErrWriterIngress
	}
	h.pin, h.revoked = pin, false
	return nil
}

func (src writerSource) acquire() (*writerHistoryLock, error) {
	return src.acquireForAgent(false)
}

// The running Agent may wait without a listener on an intact revoked pin.
// Neither a replacement file nor missing/corrupt history can use this path.
func (src writerSource) acquireForAgent(waitRevoked bool) (*writerHistoryLock, error) {
	parent, err := haagentfs.OpenRoot(src.dir)
	if err != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	h := &writerHistoryLock{parent: parent, fd: -1}
	ok := false
	defer func() {
		if !ok {
			h.close()
		}
	}()
	var st unix.Stat_t
	if unix.Fstat(parent, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
		return nil, hapgprimary.ErrWriterIngress
	}
	h.fd, err = haagentfs.PrivateDir(parent, writerHistory, false)
	fresh := errors.Is(err, unix.ENOENT)
	if fresh {
		// Only bootstrap from a validated local authorization. A surviving
		// marker distinguishes a missing history directory from first use.
		if marker, err := haagentfs.ReadFile(parent, writerInitialized, 2); err != nil || marker != nil {
			return nil, hapgprimary.ErrWriterIngress
		}
		var raw []byte
		raw, err = readWriterConfig(src.dir)
		defer clear(raw)
		if err != nil {
			return nil, hapgprimary.ErrWriterIngress
		}
		if initial, parseErr := src.parse(raw); parseErr != nil || initial.cfg.GrantHistory != nil {
			return nil, hapgprimary.ErrWriterIngress
		}
		if unix.Mkdirat(parent, writerHistory, 0700) != nil || haagentfs.PublishFile(parent, parent, writerInitialized, []byte("v1")) != nil {
			return nil, hapgprimary.ErrWriterIngress
		}
		h.fd, err = haagentfs.PrivateDir(parent, writerHistory, false)
	}
	if err != nil || unix.Flock(h.fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	if !fresh {
		h.pin, h.revoked, err = h.read()
		if err != nil {
			return nil, hapgprimary.ErrWriterIngress
		}
	}
	raw, err := readWriterConfig(src.dir)
	defer clear(raw)
	changed := fresh || err != nil || sha256.Sum256(raw) != h.pin.hash
	if changed && !fresh && h.revoke() != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	if err != nil || (!changed && h.revoked && !waitRevoked) {
		return nil, hapgprimary.ErrWriterIngress
	}
	pin, err := src.parse(raw)
	if err != nil || (fresh && pin.cfg.GrantHistory != nil) || (changed && h.publish(pin, raw) != nil) {
		return nil, hapgprimary.ErrWriterIngress
	}
	h.pin = pin
	ok = true
	return h, nil
}

// CheckWriterIngress validates the installer's read-only bind while the old
// Agent may still be serving. Startup repeats the checks under the writer lock.
func CheckWriterIngress(dir, root, id string, generation int64) error {
	return checkWriterIngress(dir, root, id, generation, false)
}

// CheckWriterConfirmation requires the exact locally accepted promotion.
func CheckWriterConfirmation(dir, root, id string, generation int64) error {
	return checkWriterIngress(dir, root, id, generation, true)
}

func checkWriterIngress(dir, root, id string, generation int64, confirm bool) error {
	src := writerSource{dir, root, id, generation}
	raw, err := readWriterConfig(dir)
	defer clear(raw)
	if err != nil {
		return hapgprimary.ErrWriterIngress
	}
	pin, err := src.parse(raw)
	if err != nil {
		return hapgprimary.ErrWriterIngress
	}
	parent, err := haagentfs.OpenRoot(dir)
	if err != nil {
		return hapgprimary.ErrWriterIngress
	}
	defer unix.Close(parent)
	fd, err := haagentfs.PrivateDir(parent, writerHistory, false)
	if errors.Is(err, unix.ENOENT) {
		if marker, err := haagentfs.ReadFile(parent, writerInitialized, 2); err == nil && marker == nil && !confirm && pin.cfg.GrantHistory == nil {
			return nil
		}
		return hapgprimary.ErrWriterIngress
	}
	if err != nil {
		return hapgprimary.ErrWriterIngress
	}
	defer unix.Close(fd)
	h := writerHistoryLock{parent: parent, fd: fd}
	prev, revoked, err := h.read()
	if confirm && (err != nil || prev.cfg.GrantKey == nil || pin.cfg.GrantKey != nil || pin.cfg.Handoff == nil) {
		return hapgprimary.ErrWriterIngress
	}
	if err != nil || !((!revoked && prev.hash == pin.hash) || h.canAdvance(pin, prev)) {
		return hapgprimary.ErrWriterIngress
	}
	return nil
}
