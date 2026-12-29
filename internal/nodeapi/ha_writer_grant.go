package nodeapi

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"time"

	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
)

// Each standby pins its own listener, database and trust key independently.
// Only the handoff and its expiry can come from the signed renewal.
func (p *writerPin) readGrant(parent int) (hapgprimary.WriterGrant, error) {
	var g hapgprimary.WriterGrant
	raw, err := haagentfs.ReadFile(parent, "writer-grant.json", 16<<10)
	w := p.cfg.Switch.DCS.Workspace
	if err != nil || json.Unmarshal(raw, &g, json.RejectUnknownMembers(true)) != nil ||
		g.Verify(p.cfg.GrantKey, time.Now()) != nil || g.Manifest != w.ManifestSHA256 || g.Generation != w.Generation ||
		g.Strict != (w.Replication == "strict_sync") || g.Proof.Previous != p.cfg.Previous || g.Proof.Current.Seat != w.Seat || !p.cfg.acceptsPromotion(p.replacement, g.Proof) {
		return hapgprimary.WriterGrant{}, hapgprimary.ErrWriterIngress
	}
	return g, nil
}

// An independently provisioned source term can authorize only one successor.
// Keep its identity across expiry, lost delivery, listener failure and restarts.
// Rolling timestamps and signatures do not change that identity.
func (p *writerPin) armGrant(h *writerHistoryLock, r hapgprimary.Runner, check hapgprimary.WriterPinCheck) (*hapgprimary.WriterGate, error) {
	if h.revoked || h.pin.hash != p.hash || !h.valid() {
		return nil, hapgprimary.ErrWriterIngress
	}
	g, err := p.readGrant(h.parent)
	if err != nil {
		return nil, err
	}
	gate, err := r.NewAgentWriterGate(p.cfg.Switch, g.Proof.Current, p.cfg.Database, check)
	if err != nil {
		return nil, err
	}
	proof, err := json.Marshal(g.Proof)
	if err != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	accepted, err := haagentfs.ReadFile(h.fd, p.successorFile(), 16<<10)
	if err != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	if accepted == nil {
		if haagentfs.PublishFile(h.fd, h.fd, p.successorFile(), proof) != nil {
			return nil, hapgprimary.ErrWriterIngress
		}
	} else if !bytes.Equal(accepted, proof) {
		return nil, hapgprimary.ErrWriterIngress
	}
	if err = p.archive(h.fd, g); err != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	err = gate.LimitPermit(func(ctx context.Context, term hapgprimary.LeaderTerm) (time.Time, error) {
		next, err := p.readGrant(h.parent)
		record, readErr := haagentfs.ReadFile(h.fd, p.successorFile(), 16<<10)
		if err != nil || readErr != nil || !bytes.Equal(record, proof) || term != g.Proof.Current || next.Proof != g.Proof || ctx.Err() != nil {
			return time.Time{}, hapgprimary.ErrWriterIngress
		}
		return next.ExpiresAt, nil
	})
	if err != nil {
		return nil, err
	}
	return gate, nil
}

// Archive verification checks signatures at issuance only. Archived grants
// never authorize connections: readGrant always requires a live renewal.
func (c WriterIngressConfig) validGrantHistory() bool {
	if len(c.GrantHistory) == 0 {
		return false
	}
	key, end := c.GrantKey, c.Previous
	if c.Handoff != nil {
		if key != nil || c.HistoryKey == nil {
			return false
		}
		key, end = c.HistoryKey, c.Handoff.Previous
	} else if c.HistoryKey != nil {
		return false
	}
	w := c.Switch.DCS.Workspace
	from := c.GrantHistory[0].Proof.Previous
	for _, g := range c.GrantHistory {
		if g.Proof.Previous != from || g.IssuedAt.After(time.Now()) || g.Verify(key, g.IssuedAt) != nil ||
			g.Manifest != w.ManifestSHA256 || g.Generation != w.Generation || g.Strict != (w.Replication == "strict_sync") {
			return false
		}
		from = g.Proof.Current
	}
	return from == end
}

// A replacement may have followed more than one remote writer since it
// joined. A promotion of this seat in the interval consumes the old receipt.
func (c WriterIngressConfig) validReplacement(a *hapgprimary.TargetReceipt) bool {
	if a == nil {
		return c.HistoryKey == nil
	}
	if c.GrantKey == nil && c.Handoff == nil {
		return false
	}
	if len(c.GrantHistory) > 0 {
		key, end := c.GrantKey, c.Previous
		if c.Handoff != nil {
			key, end = c.HistoryKey, c.Handoff.Previous
		}
		q := c.Switch
		q.Action, q.Leader, q.Target = "inspect", end.Seat, end.Seat
		if a.ValidateFollowing(q, end, c.GrantHistory, key) != nil {
			return false
		}
	}
	return c.Handoff == nil || c.acceptsPromotion(a, *c.Handoff)
}

func (c WriterIngressConfig) acceptsPromotion(a *hapgprimary.TargetReceipt, h hapgprimary.HandoffEvidence) bool {
	if a == nil {
		return true
	}
	minReplay := a.Replay
	if n := len(c.GrantHistory); n > 0 {
		minReplay = c.GrantHistory[n-1].Proof.ReplayLSN
	}
	return h.Current.Revision > a.Created && h.ReplayLSN >= minReplay
}

// Preserve the original journal name for pre-upgrade enrollments.
func (p *writerPin) successorFile() string {
	if p.cfg.GrantHistory == nil {
		return "successor"
	}
	return fmt.Sprintf("successor-%d", p.cfg.Previous.Revision)
}

// Called only during offline preflight and locked startup. A running grant
// receiver must never be repurposed by replacing its configuration file.
func (h *writerHistoryLock) canAdvance(next, old *writerPin) bool {
	a, b := old.cfg, next.cfg
	if b.GrantHistory == nil && (a.GrantKey == nil || b.GrantKey != nil) {
		return next.follows(old)
	}
	if a.Switch.Epoch >= b.Switch.Epoch || a.Switch.ID == b.Switch.ID ||
		a.Listen != b.Listen || a.Database != b.Database || a.Limit != b.Limit {
		return false
	}
	q := b.Switch
	q.ID, q.Epoch = a.Switch.ID, a.Switch.Epoch
	if !reflect.DeepEqual(a.Switch, q) {
		return false
	}
	// After all three members have recovered, an operator may explicitly
	// pin the exact locally accepted successor. This cannot be requested
	// over RPC or by the running receiver, and restores full DCS checks.
	if b.HistoryKey != nil {
		return next.replacement != nil && a.GrantKey != nil && a.GrantKey.Equal(b.HistoryKey) &&
			reflect.DeepEqual(a.GrantHistory, b.GrantHistory) && b.Handoff != nil && b.Handoff.Previous == a.Previous &&
			b.Handoff.Current == b.Previous && h.matchesSuccessor(old, *b.Handoff, false)
	}
	if b.GrantHistory == nil {
		if b.Handoff == nil || b.Handoff.Previous != a.Previous || b.Handoff.Current != b.Previous {
			return false
		}
		return h.matchesSuccessor(old, *b.Handoff, false)
	}
	if !b.validGrantHistory() {
		return false
	}
	// Re-enrollment of a still-running replacement carries the complete
	// chain from its receipt, including any previously accepted prefix.
	offset := 0
	if next.replacement != nil && len(a.GrantHistory) != 0 {
		offset = len(a.GrantHistory)
		if len(b.GrantHistory) <= offset || !reflect.DeepEqual(a.GrantHistory, b.GrantHistory[:offset]) {
			return false
		}
	}
	if b.GrantHistory[offset].Proof.Previous != a.Previous {
		return false
	}
	if a.GrantKey == nil {
		return true
	}
	return a.GrantKey.Equal(b.GrantKey) && a.GrantPort == b.GrantPort && a.GrantClientSHA256 == b.GrantClientSHA256 &&
		h.matchesSuccessor(old, b.GrantHistory[offset].Proof, true)
}

func (h *writerHistoryLock) matchesSuccessor(old *writerPin, evidence hapgprimary.HandoffEvidence, allowMissing bool) bool {
	accepted, err := haagentfs.ReadFile(h.fd, old.successorFile(), 16<<10)
	if err != nil {
		return false
	}
	if accepted == nil {
		return allowMissing
	}
	proof, err := json.Marshal(evidence)
	return err == nil && bytes.Equal(accepted, proof)
}
