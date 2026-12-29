package hapreflight

import (
	"context"
	"errors"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

type rotationAgent interface {
	StageRotation(context.Context, contracts.HATrustRequest, contracts.HATrustRequest) (string, error)
	CheckRotation(context.Context, contracts.HATrustRequest, contracts.HATrustRequest, string) error
}

// TrustOverlap contains only public pins. It does not authorize a reload.
// Recheck all seats against both installed cohorts before acting on the pins.
type TrustOverlap struct {
	ServerID, CurrentID, NextID string
	Digests                     [3]string
}

// PrepareOverlap is idempotent for a pinned pair. Failed attempts leave only
// inert public records at the Agents. No runtime CA set is changed here.
func (s Reservations) PrepareOverlap(ctx context.Context, server contracts.HAServer, current, next contracts.HATrust) (TrustOverlap, error) {
	return s.overlap(ctx, server, current, next, nil)
}

func (s Reservations) VerifyOverlap(ctx context.Context, server contracts.HAServer, current, next contracts.HATrust, pins TrustOverlap) error {
	_, err := s.overlap(ctx, server, current, next, &pins)
	return err
}

func (s Reservations) overlap(ctx context.Context, server contracts.HAServer, current, next contracts.HATrust, pins *TrustOverlap) (TrustOverlap, error) {
	var empty TrustOverlap
	agent, ok := s.Agent.(rotationAgent)
	if !ok || server.State != "prepared" || current.State != "installed" || next.State != "installed" || current.ServerID != server.ID || current.ManifestSHA256 != server.ManifestSHA256 {
		return empty, ErrTrustChanged
	}
	result := TrustOverlap{ServerID: server.ID, CurrentID: current.ID, NextID: next.ID}
	if pins != nil {
		result.Digests = pins.Digests
		if result != *pins {
			return empty, ErrTrustChanged
		}
	}
	var pairs [3]contracts.HATrustRotationRequest
	seen := map[string]bool{}
	for i, m := range server.Members {
		a, b := current.Members[i], next.Members[i]
		if m.Seat != string(rune('A'+i)) || m.NodeID != a.NodeID || m.Seat != a.Seat || a.State != "verified" || b.State != "verified" || seen[m.NodeID] {
			return empty, ErrTrustChanged
		}
		seen[m.NodeID] = true
		q := contracts.HATrustRotationRequest{Current: trustRequest(current, server, i, "check"), Next: trustRequest(next, server, i, "check"), Action: "stage"}
		if pins != nil {
			q.Action, q.Digest = "check", pins.Digests[i]
		}
		if !q.ValidAt(time.Now()) {
			return empty, ErrTrustChanged
		}
		pairs[i] = q
	}
	ctx, cancel := context.WithTimeout(ctx, trustTimeout)
	defer cancel()
	// Wait for every staging acknowledgement before starting read-only checks.
	phase := func(stage bool) error {
		var unsupported [3]bool
		var wg sync.WaitGroup
		var confirmed [3]bool
		for i, q := range pairs {
			wg.Go(func() {
				if stage {
					digest, err := agent.StageRotation(ctx, q.Current, q.Next)
					unsupported[i] = errors.Is(err, nodes.ErrHATrustRotationUnsupported)
					if err == nil && nodeidentity.ValidFingerprint(digest) {
						result.Digests[i] = digest
						confirmed[i] = true
					}
				} else {
					err := agent.CheckRotation(ctx, q.Current, q.Next, result.Digests[i])
					unsupported[i] = errors.Is(err, nodes.ErrHATrustRotationUnsupported)
					confirmed[i] = err == nil
				}
			})
		}
		wg.Wait()
		if unsupported != [3]bool{} {
			return nodes.ErrHATrustRotationUnsupported
		}
		if confirmed != [3]bool{true, true, true} || ctx.Err() != nil || !current.ExpiresAt.After(time.Now()) {
			return ErrTrustChanged
		}
		return nil
	}
	if pins == nil {
		if err := phase(true); err != nil {
			return empty, err
		}
	}
	if err := phase(false); err != nil {
		return empty, err
	}
	return result, nil
}
