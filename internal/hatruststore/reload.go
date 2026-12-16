package hatruststore

import (
	"context"
	"maps"
	"time"

	"supabase-manager/internal/contracts"
)

// ReloadPhase identifies both the leaf generation and the accepted roots.
// Adjacent phases are compatible across seats in either direction.
type ReloadPhase string

const (
	CurrentOnly    ReloadPhase = "current"
	CurrentOverlap ReloadPhase = "current-dual"
	NextOverlap    ReloadPhase = "next-dual"
	NextOnly       ReloadPhase = "next"
)

// WithReloadFiles loads the selected identity only after authenticating both
// installations and the staged overlap. The local callback must consume the
// files synchronously, never retain or send PEM buffers, and never re-enter
// this store. The two original installations stay immutable.
func WithReloadFiles(ctx context.Context, root string, pair contracts.HATrustRotationRequest, phase ReloadPhase, load func(map[string][]byte) error) error {
	if load == nil || pair.Action != "check" || !pair.ValidAt(time.Now()) {
		return errUnavailable
	}
	selected := pair.Current
	switch phase {
	case CurrentOnly, CurrentOverlap:
	case NextOnly, NextOverlap:
		selected = pair.Next
	default:
		return errUnavailable
	}
	_, _, err := rotation(ctx, root, pair.Current, pair.Next, pair.Digest, func(dir int, roots map[string][]byte) error {
		if len(roots) != 4 {
			return errUnavailable
		}
		return inspectLocked(ctx, dir, selected, func(files map[string][]byte) error {
			if ctx.Err() != nil || !pair.ValidAt(time.Now()) {
				return errUnavailable
			}
			if phase == CurrentOverlap || phase == NextOverlap {
				files = maps.Clone(files)
				maps.Copy(files, roots)
			}
			return load(files)
		})
	})
	return err
}
