package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"time"

	"supabase-manager/internal/contracts"
)

// RunRemote separates the old host from the controller. The controller
// still needs local access to both pinned standbys. An unreachable old host
// is never assumed to be isolated. No RPC can choose the recipients.
func (c LocalFailover) RunRemote(ctx context.Context, old RemoteFencePeer, issuer WriterGrantIssuer) (HandoffEvidence, error) {
	var zero HandoffEvidence
	if old.Previous != c.DCS.Previous || !issuer.valid(c.Witness) || c.Fence != nil {
		return zero, ErrOldWriter
	}
	probe, err := old.Probe(c.Witness)
	if err != nil {
		return zero, err
	}
	var deleted int64
	c.Fence = func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		n, s, e := probe(ctx, q)
		if e == nil {
			deleted = q.DeletedAt
		}
		return n, s, e
	}
	ctx, cancel := context.WithDeadline(ctx, old.ExpiresAt)
	defer cancel()
	armed, err := c.AuthorizePatroni(ctx)
	if err != nil {
		return zero, err
	}
	proof, err := armed.RunPatroni(ctx)
	if err != nil {
		return zero, err
	}
	for _, pin := range c.Replicas {
		q := pin.request
		if q.DCS.Workspace.Seat != proof.Current.Seat {
			continue
		}
		q.Action, q.Leader, q.Target = "ready", proof.Current.Seat, proof.Current.Seat
		observe := func(ctx context.Context) (LeaderObservation, error) {
			return pin.runner.observeLeader(ctx, q, func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
				if len(args) >= 3 && args[0] == "container" && args[1] == "exec" && args[2] != pin.container {
					return nil, ErrLeadershipUnknown
				}
				return docker(ctx, in, args...)
			})
		}
		return proof, c.renewRemote(ctx, issuer, q, proof, deleted, probe, observe)
	}
	return proof, ErrReconcilePromotion
}

func (c LocalFailover) renewRemote(ctx context.Context, issuer WriterGrantIssuer, q contracts.HASwitchRequest, proof HandoffEvidence, deleted int64, probe IsolationProbe, observe func(context.Context) (LeaderObservation, error)) error {
	if c.WithOwnership == nil || c.Alert == nil || proof.Previous != c.DCS.Previous || len(c.Witness) != ed25519.PublicKeySize || !issuer.valid(c.Witness) {
		return ErrWriterIngress
	}
	ctx, cancel := context.WithDeadline(ctx, q.DCS.Trust.ExpiresAt)
	defer cancel()
	gate, err := promotedGate(proof, deleted, q.DCS.Workspace.Replication == "strict_sync", q.DCS.Trust.ExpiresAt, c.Witness, probe, observe)
	if err != nil {
		return err
	}

	for ctx.Err() == nil {
		started := time.Now()
		sample, stop := context.WithTimeout(ctx, leaderLifetime)
		checked := false
		reason := "ownership"
		err := c.WithOwnership(sample, func() error {
			gate.refresh(sample)
			t, _, e := gate.Permit()
			// The signed renewal is the only output. Do not retain the
			// sampled permit past the ownership check.
			gate.mu.Lock()
			gate.revoke(ErrLeadershipUnknown)
			gate.mu.Unlock()
			if e != nil || t != proof.Current {
				reason = "leader_unverified"
				if e == ErrOldWriter {
					reason = "isolation_unverified"
				}
				return ErrLeadershipUnknown
			}
			checked = true
			return nil
		})
		if err == nil && checked {
			err = issuer.renew(sample, q, proof, started)
		} else {
			err = failoverFailure{reason, ErrLeadershipUnknown}
		}
		stop()
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			c.Alert(err)
		}
		if gate.invalid {
			return ErrReconcilePromotion
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return ctx.Err()
}
