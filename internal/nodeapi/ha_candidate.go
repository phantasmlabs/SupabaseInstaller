package nodeapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
)

// The import claim identifies the source volume. The joined receipt identifies
// the independently generated destination. Only the additional ready marker
// permits the next enrollment to use the latter for sampling or observation.
type candidateRecord struct {
	Offer      hapgprimary.RejoinOffer
	Target     hapgprimary.TargetReceipt
	Deployment [32]byte
	Image      string
}

func candidateDeployment(q contracts.HASwitchRequest) [32]byte {
	q.Action, q.Leader, q.Target, q.ID, q.Epoch = "", "", "", "", 0
	raw, _ := json.Marshal(q)
	return sha256.Sum256(raw)
}

func candidateDir(root string, w contracts.HAWorkspaceRequest) (int, error) {
	parent, e := haagentfs.OpenRoot(root)
	if e != nil {
		return -1, e
	}
	defer unix.Close(parent)
	return haagentfs.PrivateDir(parent, ".ha-work-"+w.NodeID, false)
}

func readCandidate(r hapgprimary.Runner, q contracts.HASwitchRequest) (*candidateRecord, bool, error) {
	w := q.DCS.Workspace
	fd, e := candidateDir(r.Root, w)
	if errors.Is(e, unix.ENOENT) {
		return nil, false, nil
	}
	if e != nil {
		return nil, false, e
	}
	defer unix.Close(fd)
	read := func(s string, n int64) ([]byte, error) { return haagentfs.ReadFile(fd, w.ID+s, n) }
	claim, e := read(".replacement", 64)
	if e != nil {
		return nil, false, e
	}
	raw, e := read(".replacement-joined", 8192)
	if e != nil {
		return nil, false, e
	}
	ready, e := read(".replacement-ready", sha256.Size+8)
	if e != nil {
		return nil, false, e
	}
	if claim == nil && raw == nil && ready == nil {
		return nil, false, nil
	}
	var c candidateRecord
	if json.Unmarshal(raw, &c) != nil {
		return nil, false, errTakeover
	}
	canonical, e := json.Marshal(c)
	o := c.Offer
	h := o.Proof
	if e != nil || !bytes.Equal(raw, canonical) || c.Deployment != candidateDeployment(q) || c.Image != r.Image ||
		len(claim) != 64 || string(claim) != o.Standby.Binding || w.ManifestSHA256 != o.Manifest ||
		h.Previous.Seat != w.Seat || h.Previous.Scope != w.Scope || h.Current.SystemID != q.SystemID ||
		h.Current.ValidateHandoff(h.Previous, &h, w.Replication == "strict_sync") != nil ||
		o.DeletedAt <= h.Previous.Revision || o.DeletedAt >= h.Current.Revision || o.Standby.Leader != h.Current || o.Standby.Seat != w.Seat ||
		c.Target.Standby.Leader != h.Current || !c.Target.MatchesImport(o) || c.Target.Replay < o.Replay || o.Replay < h.ReplayLSN {
		return nil, false, errTakeover
	}
	verify := q
	verify.Action, verify.Leader, verify.Target = "inspect", h.Current.Seat, h.Current.Seat
	if !c.Target.ValidFor(verify) {
		return nil, false, errTakeover
	}
	for _, suffix := range []string{".primary", ".pgseed", ".pgstandby", ".purge"} {
		if b, e := read(suffix, 64); e != nil || b != nil {
			return nil, false, errTakeover
		}
	}
	if ready != nil {
		if len(ready) != 8+sha256.Size {
			return nil, false, errTakeover
		}
		watermark := binary.BigEndian.Uint64(ready[:8])
		hash := sha256.Sum256(append(raw, ready[:8]...))
		if watermark < c.Target.Replay || !bytes.Equal(ready[8:], hash[:]) {
			return nil, false, errTakeover
		}
		c.Target.Replay = watermark
	}
	return &c, ready != nil, nil
}

func publishCandidate(r hapgprimary.Runner, q contracts.HASwitchRequest, c candidateRecord, watermark uint64) error {
	fd, e := candidateDir(r.Root, q.DCS.Workspace)
	if e != nil {
		return e
	}
	defer unix.Close(fd)
	raw, e := json.Marshal(c)
	if e != nil {
		return e
	}
	suffix := ".replacement-joined"
	if watermark != 0 {
		loaded, already, e := readCandidate(r, q)
		if e != nil || loaded == nil || *loaded != c || already || watermark < c.Target.Replay {
			return errTakeover
		}
		position := binary.BigEndian.AppendUint64(nil, watermark)
		hash := sha256.Sum256(append(raw, position...))
		raw, suffix = append(position, hash[:]...), ".replacement-ready"
	}
	return haagentfs.PublishFile(fd, fd, q.DCS.Workspace.ID+suffix, raw)
}

func (s *TakeoverService) targetFor(o hapgprimary.RejoinOffer) hapgprimary.RejoinTarget {
	r := s.cfg.replacement
	t := hapgprimary.RejoinTarget{Runner: s.runner, Request: r.request, DCS: s.cfg.DCS, Password: r.password, RootKey: r.key, MinReplay: o.Replay}
	t.Request.Leader, t.Request.Target = o.Proof.Current.Seat, o.Proof.Current.Seat
	t.Guard = func(ctx context.Context, h hapgprimary.HandoffEvidence) error {
		if h != o.Proof || s.cfg.Verify() != nil {
			return errTakeover
		}
		return o.CheckWitness(ctx, r.witness, r.probe)
	}
	return t
}

// Hold the workspace locks for one verification at a time. A transient lag
// or missing peer never consumes the authorization or triggers another import.
func (s *TakeoverService) qualify(ctx context.Context, c candidateRecord) {
	if !s.cfg.replacement.autoCandidate {
		return
	}
	h := c.Offer.Proof
	if h.Previous != s.cfg.DCS.Previous {
		return
	}
	target := s.targetFor(c.Offer)
	next := target.Request
	next.Action = "inspect"
	var last time.Time
	for ctx.Err() == nil {
		attempt, stop := context.WithTimeout(ctx, 30*time.Second)
		err := s.replacementOwned(attempt, func() error {
			latest, ready, e := readCandidate(s.runner, next)
			if e != nil || latest == nil || *latest != c {
				return errTakeover
			}
			if ready {
				return nil
			}
			joined, e := target.ResumeTarget(attempt, h, c.Target)
			if e != nil {
				return e
			}
			if _, e = joined.AuthorizeTarget(attempt, target, h, next); e != nil {
				return e
			}
			if attempt.Err() != nil || s.cfg.Verify() != nil {
				return errTakeover
			}
			return publishCandidate(s.runner, next, c, joined.Replay)
		})
		stop()
		if err == nil {
			slog.Info("HA replacement qualified for next enrollment", "seat", c.Target.Standby.Seat, "revision", h.Current.Revision)
			return
		}
		if time.Since(last) >= time.Minute && ctx.Err() == nil {
			slog.Warn("HA replacement waiting for verified candidate eligibility")
			last = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// A replacement has no claim on the seed or original standby volume. Its
// independent proof must still match while all local lifecycle locks are held.
func bindCandidate(r *hapgprimary.Runner, q contracts.HASwitchRequest, term hapgprimary.LeaderTerm) error {
	c, ready, e := readCandidate(*r, q)
	if e != nil {
		return e
	}
	if c == nil {
		return nil
	}
	if !ready || c.Offer.Proof.Current != term {
		return errTakeover
	}
	r.Replacement = &c.Target
	return nil
}

func withCandidate(ctx context.Context, r hapgprimary.Runner, q contracts.HASwitchRequest, fn func() error) error {
	valid := func() bool {
		c, ready, e := readCandidate(r, q)
		return e == nil && ready && c != nil && r.Replacement != nil && *r.Replacement == c.Target && ctx.Err() == nil && q.ValidAt(time.Now())
	}
	if !valid() {
		return errTakeover
	}
	if e := fn(); e != nil {
		return e
	}
	if !valid() {
		return errTakeover
	}
	return nil
}
