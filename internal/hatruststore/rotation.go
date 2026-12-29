package hatruststore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

// StageRotation publishes a public-only overlap record without modifying
// either immutable installation. Both requests must be checks authenticated
// by the caller for this Agent. The result pins the exact pair and CA bytes.
func StageRotation(ctx context.Context, root string, current, next contracts.HATrustRequest) (string, error) {
	_, digest, err := rotation(ctx, root, current, next, "", nil)
	return digest, err
}

// CheckRotation is read-only. Never trust the staged file on its own.
// Rebuild the overlap from both verified installations and match the pinned
// receipt before returning independent PEM buffers for the runtime.
func CheckRotation(ctx context.Context, root string, current, next contracts.HATrustRequest, receipt string) (map[string][]byte, error) {
	if !nodeidentity.ValidFingerprint(receipt) {
		return nil, errUnavailable
	}
	roots, _, err := rotation(ctx, root, current, next, receipt, nil)
	return roots, err
}

func rotationName(current, next contracts.HATrustRequest) string {
	return current.ID + "." + next.ID + ".overlap"
}

func rotation(ctx context.Context, root string, current, next contracts.HATrustRequest, receipt string, use func(int, map[string][]byte) error) (map[string][]byte, string, error) {
	op := contracts.HATrustRotationRequest{Current: current, Next: next, Action: "stage", Digest: receipt}
	if receipt != "" {
		op.Action = "check"
	}
	if ctx.Err() != nil || !op.ValidAt(time.Now()) {
		return nil, "", errUnavailable
	}
	parent, err := haagentfs.OpenRoot(root)
	if err != nil {
		return nil, "", errUnavailable
	}
	defer unix.Close(parent)
	name := ".ha-trust-" + current.NodeID
	dir, err := haagentfs.PrivateDir(parent, name, false)
	if err != nil {
		return nil, "", errUnavailable
	}
	defer unix.Close(dir)
	valid := func() bool {
		now := time.Now()
		return ctx.Err() == nil && current.ValidAt(now) && next.ValidAt(now) && haagentfs.SameDir(parent, dir, name)
	}
	if haagentfs.Lock(ctx, dir) != nil || !valid() {
		return nil, "", errUnavailable
	}
	var roots map[string][]byte
	err = inspectLocked(ctx, dir, current, func(first map[string][]byte) error {
		return inspectLocked(ctx, dir, next, func(second map[string][]byte) error {
			var buildErr error
			roots, buildErr = hapki.RotationRoots(current.Scope, current.Seat, first, second, current.ExpiresAt, next.ExpiresAt, time.Now())
			return buildErr
		})
	})
	if err != nil || !valid() {
		return nil, "", errUnavailable
	}
	raw, err := json.Marshal(struct {
		Current, Next []byte
		Roots         map[string][]byte
	}{binding(current), binding(next), roots})
	if err != nil {
		return nil, "", errUnavailable
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if receipt != "" && receipt != digest {
		return nil, "", errUnavailable
	}
	file := rotationName(current, next)
	stored, err := haagentfs.ReadFile(dir, file, 64<<10)
	if err != nil {
		return nil, "", errUnavailable
	}
	if stored == nil && receipt == "" {
		if haagentfs.PublishFile(dir, dir, file, raw) != nil {
			return nil, "", errUnavailable
		}
		stored, err = haagentfs.ReadFile(dir, file, 64<<10)
	}
	if err != nil || !bytes.Equal(stored, raw) || !valid() || receipt == "" && unix.Fsync(dir) != nil {
		return nil, "", errUnavailable
	}
	if use != nil && (use(dir, roots) != nil || !valid()) {
		return nil, "", errUnavailable
	}
	return roots, digest, nil
}
