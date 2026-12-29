package haagentfs

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"

	"golang.org/x/sys/unix"
)

// The file contains a big-endian epoch, the 32-byte operation ID and one
// completion flag. Only the final role check can seal an epoch.
const switchRecordSize = 8 + 32 + 1

func validSwitchRecord(raw []byte) bool {
	return len(raw) == switchRecordSize && binary.BigEndian.Uint64(raw) != 0 &&
		opIDPattern.Match(raw[8:40]) && raw[40] <= 1
}

// CheckSwitchIdle is read-only and requires the caller's workspace lock.
// Planned changes span several RPCs. Their unsealed record must keep an
// autonomous sampler out even between calls or after an Agent restart.
func CheckSwitchIdle(root, node, id, op string, epoch int64) error {
	return checkSwitchRecord(root, node, id, op, epoch, false)
}

// CheckSwitchConfirmed requires the exact sealed operation. An absent or
// merely older record is sufficient for idle checks, never for recovery.
func CheckSwitchConfirmed(root, node, id, op string, epoch int64) error {
	return checkSwitchRecord(root, node, id, op, epoch, true)
}

func checkSwitchRecord(root, node, id, op string, epoch int64, exact bool) error {
	if !opIDPattern.MatchString(id) || !opIDPattern.MatchString(op) || epoch <= 0 {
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
	old, err := ReadFile(base, id+".switch", switchRecordSize)
	if err != nil || !SameDir(parent, base, node) {
		return errUnavailable
	}
	if old == nil && !exact {
		return nil
	}
	if !validSwitchRecord(old) || old[40] != 1 {
		return errUnavailable
	}
	prev := binary.BigEndian.Uint64(old)
	if exact && prev != uint64(epoch) || prev > uint64(epoch) || prev == uint64(epoch) && string(old[8:40]) != op {
		return errUnavailable
	}
	return nil
}

// ClaimSwitch is called under the workspace lock. A delayed command from
// an earlier transition must never undo a newer transition after restart.
func ClaimSwitch(root, node, id, op string, epoch int64, seal bool) error {
	if !opIDPattern.MatchString(id) || !opIDPattern.MatchString(op) || epoch <= 0 {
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
	name := id + ".switch"
	old, err := ReadFile(base, name, switchRecordSize)
	if err != nil {
		return errUnavailable
	}
	if old != nil {
		if !validSwitchRecord(old) {
			return errUnavailable
		}
		prev := binary.BigEndian.Uint64(old)
		if prev > uint64(epoch) {
			return errUnavailable
		}
		if prev == uint64(epoch) {
			sealed := old[40] == 1
			if string(old[8:40]) != op || sealed && !seal {
				return errUnavailable
			}
			if sealed == seal {
				return unix.Fsync(base)
			}
		}
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return errUnavailable
	}
	tmp := name + "-" + hex.EncodeToString(nonce[:])
	data := append(binary.BigEndian.AppendUint64(nil, uint64(epoch)), op...)
	if seal {
		data = append(data, 1)
	} else {
		data = append(data, 0)
	}
	if WriteNew(base, tmp, data) != nil {
		return errUnavailable
	}
	if !SameDir(parent, base, node) || unix.Renameat(base, tmp, base, name) != nil {
		unix.Unlinkat(base, tmp, 0)
		return errUnavailable
	}
	return unix.Fsync(base)
}
