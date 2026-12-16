package haworkspace

import (
	"bytes"
	"crypto/sha256"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// ClaimSeed runs under the workspace and trust locks. The intent is kept
// outside both Docker volumes so losing both can never trigger a fresh initdb.
// Only the first claimant may write. All later calls must use read-only checks.
func ClaimSeed(root string, req contracts.HASeedRequest, image string) (bool, error) {
	if !req.ValidAt(time.Now()) || image == "" {
		return false, errUnavailable
	}
	w := req.DCS.Workspace
	parent, err := haagentfs.OpenRoot(root)
	if err != nil {
		return false, errUnavailable
	}
	defer unix.Close(parent)
	base, err := haagentfs.PrivateDir(parent, ".ha-work-"+w.NodeID, false)
	if err != nil {
		return false, errUnavailable
	}
	defer unix.Close(base)
	if pin, err := haagentfs.ReadFile(base, w.ID+".replacement", 64); err != nil || pin != nil {
		return false, errUnavailable
	}
	name := w.ID + ".pgseed"
	proof := sha256.Sum256(append(binding(w), []byte(req.ID+"\x00"+image)...))
	raw, err := haagentfs.ReadFile(base, name, sha256.Size)
	if err != nil || raw != nil && !bytes.Equal(raw, proof[:]) {
		return false, errUnavailable
	}
	// If a prior attempt reached the write boundary, a failed read-only
	// recovery must not cause Manager to send credentials again.
	if raw != nil && req.Action == "probe" {
		return false, errUnavailable
	}
	if raw != nil || req.Action == "probe" {
		return false, nil
	}
	if req.Action != "initialize" || haagentfs.PublishFile(base, base, name, proof[:]) != nil {
		return false, errUnavailable
	}
	return true, nil
}
