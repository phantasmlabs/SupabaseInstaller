package nodeapi

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"log/slog"
	"os"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
)

type replacementDocument struct {
	AutoCandidate bool                      `json:"autoCandidate,omitempty"`
	Request       contracts.HASwitchRequest `json:"request"`
	Sources       []replacementSource       `json:"sources"`
	MaxBytes      int64                     `json:"maxBytes"`
}
type replacementSource struct {
	Seat string           `json:"seat"`
	Peer takeoverEndpoint `json:"peer"`
}
type replacementExport struct {
	Address      string `json:"address"`
	ClientSHA256 string `json:"clientSHA256"`
	MaxBytes     int64  `json:"maxBytes"`
}
type replacementService struct {
	autoCandidate bool
	request       contracts.HASwitchRequest
	transfers     map[string]hapgprimary.RejoinTransfer
	witness       ed25519.PublicKey
	probe         hapgprimary.IsolationProbe
	password, key []byte
}

func (r *replacementService) clear() {
	if r != nil {
		clear(r.password)
		clear(r.key)
	}
}

func (c *TakeoverConfig) replacementConfig(fd int, d takeoverDocument, probe hapgprimary.IsolationProbe, now time.Time) error {
	spec := d.Replacement
	tls, e := c.credentials(fd, "rejoin", false, now)
	if e != nil {
		return e
	}
	q := spec.Request
	w := q.DCS.Workspace
	c.DCS.StrictSync = w.Replication == "strict_sync"
	r := &replacementService{autoCandidate: spec.AutoCandidate, request: q, witness: d.Witness, probe: probe, transfers: make(map[string]hapgprimary.RejoinTransfer)}
	seen := map[string]bool{d.Fence.Address: true}
	for _, source := range spec.Sources {
		ep, e := d.peer(tls, source.Peer, false)
		t := hapgprimary.RejoinTransfer{TLS: ep, Manifest: w.ManifestSHA256, Strict: c.DCS.StrictSync, MaxBytes: spec.MaxBytes}
		seat := source.Seat
		if e != nil || t.Validate(false) != nil || seen[source.Peer.Address] || seat == w.Seat || seat != "A" && seat != "B" && seat != "C" {
			return errTakeoverConfig
		}
		seen[source.Peer.Address] = true
		r.transfers[seat] = t
	}
	if len(r.transfers) != 2 {
		return errTakeoverConfig
	}
	r.password = c.read(fd, "rejoin.password")
	r.key = c.read(fd, "rejoin.root-key")
	var key [32]byte
	defer clear(key[:])
	if len(r.password) != 43 || !contracts.ValidHARootKey(r.key) {
		r.clear()
		return errTakeoverConfig
	}
	n, e := base64.RawURLEncoding.Strict().Decode(key[:], r.password)
	if e != nil || n != 32 {
		r.clear()
		return errTakeoverConfig
	}
	c.replacement = r
	return nil
}

// Retry unavailable peers, never an ambiguous import. A receiver may create
// at most one replacement volume in a single enrollment, including restarts.
func (s *TakeoverService) receive(ctx context.Context) {
	r := s.cfg.replacement
	if previous, ready, e := readCandidate(s.runner, r.request); e != nil {
		slog.Error("HA replacement claim incomplete; inspect before recovery")
		return
	} else if previous != nil {
		if !ready {
			s.qualify(ctx, *previous)
		}
		return
	}
	for ctx.Err() == nil {
		for seat, transfer := range r.transfers {
			var target hapgprimary.RejoinTarget
			var record candidateRecord
			var v hapgprimary.CleanStandby
			attempted := false
			attempt, cancel := context.WithTimeout(ctx, 30*time.Minute)
			offer, e := transfer.Pull(attempt, func(life context.Context, o hapgprimary.RejoinOffer, in io.Reader) error {
				if o.Proof.Current.Seat != seat || s.cfg.Verify() != nil {
					return errTakeover
				}
				target = s.targetFor(o)
				if target.Check(life, o.Proof) != nil {
					return errTakeover
				}
				return s.replacementOwned(life, func() error {
					attempted = true
					if e := s.claimReplacement(o); e != nil {
						return e
					}
					var err error
					v, err = s.runner.ImportRejoin(life, o, in)
					return err
				})
			})
			cancel()
			if !attempted {
				continue
			}
			if e == nil {
				e = s.replacementOwned(ctx, func() error {
					joined, err := target.Join(ctx, offer.Proof, v)
					if err != nil {
						return err
					}
					receipt, err := joined.TargetReceipt()
					if err != nil {
						return err
					}
					record = candidateRecord{Offer: offer, Target: receipt, Deployment: candidateDeployment(r.request), Image: s.runner.Image}
					if err = publishCandidate(s.runner, r.request, record, 0); err != nil {
						return err
					}
					slog.Info("HA replacement joined as restricted replica", "seat", v.Seat, "volume", v.Volume, "replay", joined.Replay)
					return nil
				})
			}
			if e != nil {
				slog.Error("HA replacement incomplete; keep original isolated and inspect new volume", "volume", v.Volume)
			} else {
				s.qualify(ctx, record)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *TakeoverService) replacementOwned(ctx context.Context, fn func() error) error {
	d := s.cfg.replacement.request.DCS
	root := s.runner.Root
	return haworkspace.WithDCS(ctx, root, d.Workspace, "check", d.ID, func() error {
		return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
			local := hadcs.Runner{Image: os.Getenv("NODE_HA_ETCD_IMAGE")}
			if local.CheckMember(ctx, root, d) != nil {
				return errTakeover
			}
			return s.owned(ctx, fn)
		})
	})
}

func (s *TakeoverService) claimReplacement(o hapgprimary.RejoinOffer) error {
	w := s.cfg.replacement.request.DCS.Workspace
	parent, e := haagentfs.OpenRoot(s.runner.Root)
	if e != nil {
		return errTakeover
	}
	defer unix.Close(parent)
	base, e := haagentfs.PrivateDir(parent, ".ha-work-"+w.NodeID, false)
	if e != nil {
		return errTakeover
	}
	defer unix.Close(base)
	for _, suffix := range []string{".primary", ".pgseed", ".pgstandby", ".replacement"} {
		if b, e := haagentfs.ReadFile(base, w.ID+suffix, 64); e != nil || b != nil {
			return errTakeover
		}
	}
	if haagentfs.PublishFile(base, base, w.ID+".replacement", []byte(o.Standby.Binding)) != nil {
		return errTakeover
	}
	return unix.Fsync(base)
}
