package nodeapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
	"supabase-manager/internal/nodeidentity"
)

// Constructing the sampler validates immutable local settings only. The
// installation check cannot call Docker or assume the standby already exists.
func takeoverOwnership(root string, q contracts.HASwitchRequest) (hapgprimary.Runner, hapgprimary.WriterPinCheck, error) {
	r, check, err := takeoverReplicaOwnership(root, q)
	if err != nil || r.Replacement != nil && r.Replacement.Standby.Leader.Seat != q.Leader {
		return r, nil, hapgprimary.ErrCandidate
	}
	return r, check, nil
}

// A surviving replacement retains its original receipt. Its caller must
// validate the signed chain before using it in a later term.
func takeoverReplicaOwnership(root string, q contracts.HASwitchRequest) (hapgprimary.Runner, hapgprimary.WriterPinCheck, error) {
	if q.Action != "inspect" || q.DCS.Workspace.Seat == q.Leader {
		return hapgprimary.Runner{}, nil, hapgprimary.ErrCandidate
	}
	r, e := takeoverRunner(root, q)
	if e != nil {
		return r, nil, e
	}
	etcd := os.Getenv("NODE_HA_ETCD_IMAGE")
	c, ready, e := readCandidate(r, q)
	if e != nil || c != nil && !ready {
		return r, nil, hapgprimary.ErrCandidate
	}
	if c != nil {
		r.Replacement = &c.Target
	}
	return r, checkedStandby(r, q, hadcs.Runner{Image: etcd}.CheckMember), nil
}

// Hold the same locks in the same order as the Agent's standby and switch
// handlers, including during the final pre-promote check. Never use these
// locks on the controller side: its RPC may call back into this very Agent.
func standbyOwnershipCheck(root string, q contracts.HASwitchRequest, checkDCS func(context.Context, string, contracts.HADCSRequest) error) hapgprimary.WriterPinCheck {
	return checkedStandby(hapgprimary.Runner{Root: root}, q, checkDCS)
}
func checkedStandby(r hapgprimary.Runner, q contracts.HASwitchRequest, checkDCS func(context.Context, string, contracts.HADCSRequest) error) hapgprimary.WriterPinCheck {
	root := r.Root
	d := q.DCS
	w := d.Workspace
	node := ".ha-work-" + w.NodeID
	seed := os.Getenv("NODE_HA_SEED_IMAGE")
	pin := contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: d, Action: "check"}
	if w.Seat == "A" {
		pin.Action = "export"
	}
	_, op, proof := standbyPin(pin)
	return func(ctx context.Context, fn func() error) error {
		if fn == nil || ctx.Err() != nil || !q.ValidAt(time.Now()) {
			return hapgprimary.ErrCandidate
		}
		ctx, cancel := context.WithDeadline(ctx, d.Trust.ExpiresAt)
		defer cancel()
		return haworkspace.WithDCS(ctx, root, w, "check", d.ID, func() error {
			if err := haagentfs.CheckSwitchIdle(root, node, w.ID, q.ID, q.Epoch); err != nil {
				return err
			}
			return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
				if err := checkDCS(ctx, root, d); err != nil {
					return err
				}
				if r.Replacement != nil {
					return withCandidate(ctx, r, q, fn)
				}
				if w.Seat == "A" {
					if _, err := haworkspace.ClaimSeed(root, contracts.HASeedRequest{ID: q.SeedID, DCS: d, Action: "check"}, seed); err != nil {
						return err
					}
				}
				return haagentfs.WithPrimary(ctx, root, node, w.ID, "check", op, proof[:], func() error {
					if ctx.Err() != nil || !time.Now().Before(d.Trust.ExpiresAt) {
						return hapgprimary.ErrCandidate
					}
					if err := fn(); err != nil {
						return err
					}
					if ctx.Err() != nil || !time.Now().Before(d.Trust.ExpiresAt) {
						return hapgprimary.ErrCandidate
					}
					return nil
				})
			})
		})
	}
}

func takeoverRunner(root string, q contracts.HASwitchRequest) (hapgprimary.Runner, error) {
	image, etcd := os.Getenv("NODE_HA_STANDBY_IMAGE"), os.Getenv("NODE_HA_ETCD_IMAGE")
	validImage := func(s string) bool {
		digest, ok := strings.CutPrefix(s, "sha256:")
		return ok && nodeidentity.ValidFingerprint(digest)
	}
	if !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root || strings.ContainsAny(root, ",\"\n\r\x00") ||
		!validImage(image) || !validImage(etcd) || !q.ValidAt(time.Now()) {
		return hapgprimary.Runner{}, hapgprimary.ErrCandidate
	}
	r := hapgprimary.Runner{Root: root, Image: image, WriterAccess: writerEnabled()}
	// PinReplica brackets the initial sample with linearizable reads.
	// Subsequent elections recheck the vacancy on both controller and target.
	if q.DCS.Workspace.Seat == "A" {
		r.SeedImage = os.Getenv("NODE_HA_SEED_IMAGE")
		if !validImage(r.SeedImage) || r.Image != os.Getenv("NODE_HA_PRIMARY_IMAGE") {
			return hapgprimary.Runner{}, hapgprimary.ErrCandidate
		}
	}
	return r, nil
}
