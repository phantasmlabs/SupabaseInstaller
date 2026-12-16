package nodeapi

import (
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapgprimary"
)

// Replacement B joined under A, followed C and a new A, then won the next election.
// The original A->C->A chain must remain bound after disabling live renewal.
func TestReplacementWriterRecovery(t *testing.T) {
	q, r, first := replacementEnrollment(t)
	w := q.DCS.Workspace
	q.Action, q.Leader, q.Target = "ready", w.Seat, w.Seat
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Chmod(dir, 0700))
	src := writerSource{dir, r.Root, w.NodeID, w.Generation}
	pub, key, err := ed25519.GenerateKey(nil)
	must(err)
	cfg := WriterIngressConfig{Switch: q, GrantKey: pub, Previous: first, Listen: netip.MustParseAddr("10.0.0.1"), Database: netip.MustParseAddr("10.0.0.2"), Limit: 3}
	write := func(c WriterIngressConfig) {
		t.Helper()
		raw, err := json.Marshal(c)
		must(err)
		must(os.WriteFile(filepath.Join(dir, "writer-ingress.json"), raw, 0600))
	}
	write(cfg)
	h, err := src.acquire()
	must(err)
	h.close()
	grant := func(from, to hapgprimary.LeaderTerm, replay uint64, at time.Time) hapgprimary.WriterGrant {
		t.Helper()
		g := hapgprimary.WriterGrant{Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true, IssuedAt: at, ExpiresAt: at.Add(9 * time.Second), Proof: hapgprimary.HandoffEvidence{Previous: from, Current: to, ReplayTimeline: from.Timeline, Synchronous: true, OldWriterIsolated: true, ReplayLSN: replay, FlushLSN: replay}}
		must(g.Sign(key))
		return g
	}
	next := first
	next.Seat, next.Timeline, next.Revision, next.Lease = "C", 4, 52, 61
	cfg.Previous = next
	cfg.Switch.ID = strings.Repeat("e", 32)
	cfg.Switch.Epoch++
	start := time.Now().UTC().Add(-time.Minute)
	cfg.GrantHistory = []hapgprimary.WriterGrant{grant(first, next, 118, start)}
	write(cfg)
	if CheckWriterIngress(dir, r.Root, w.NodeID, w.Generation) == nil {
		t.Fatal("accepted history before qualified replay")
	}
	bad := next
	bad.Revision = r.Replacement.Created
	cfg.Previous = bad
	cfg.GrantHistory[0] = grant(first, bad, 125, start)
	write(cfg)
	if CheckWriterIngress(dir, r.Root, w.NodeID, w.Generation) == nil {
		t.Fatal("accepted history before replacement registration")
	}
	cfg.Previous = next
	cfg.GrantHistory[0] = grant(first, next, 125, start)
	write(cfg)
	h, err = src.acquire()
	must(err)
	h.close()
	// A second remote election must append to the locally pinned prefix.
	another := next
	another.Seat, another.Timeline, another.Revision, another.Lease = "A", 5, 67, 70
	cfg.Previous = another
	cfg.Switch.ID = strings.Repeat("f", 32)
	cfg.Switch.Epoch++
	prefix := cfg.GrantHistory[0]
	cfg.GrantHistory = []hapgprimary.WriterGrant{grant(next, another, 137, start.Add(time.Second))}
	write(cfg)
	if CheckWriterIngress(dir, r.Root, w.NodeID, w.Generation) == nil {
		t.Fatal("missing prefix")
	}
	cfg.GrantHistory = append([]hapgprimary.WriterGrant{grant(first, next, 126, start)}, cfg.GrantHistory...)
	write(cfg)
	if CheckWriterIngress(dir, r.Root, w.NodeID, w.Generation) == nil {
		t.Fatal("substituted prefix")
	}
	cfg.GrantHistory[0] = prefix
	write(cfg)
	h, err = src.acquire()
	must(err)
	next = another
	defer func() {
		if h != nil {
			h.close()
		}
	}()
	final := next
	final.Seat, final.Timeline, final.Revision, final.Lease = w.Seat, 6, 71, 73
	deliver := hapgprimary.WriterGrantDirectory(dir, pub)
	must(deliver(t.Context(), grant(next, final, 136, time.Now().UTC())))
	if _, err := h.pin.arm(h); err == nil {
		t.Fatal("accepted stale grant")
	}
	live := grant(next, final, 145, time.Now().UTC())
	must(deliver(t.Context(), live))
	_, err = h.pin.arm(h)
	must(err)
	auto, err := src.confirmation(t.Context(), func(_ context.Context, p *writerPin, term hapgprimary.LeaderTerm) error {
		if !sameReplacement(p.replacement, r.Replacement) || term != final {
			t.Fatal("wrong candidate or term")
		}
		return nil
	})
	must(err)
	var confirmed WriterIngressConfig
	must(json.Unmarshal(auto, &confirmed))
	if confirmed.GrantKey != nil || !pub.Equal(confirmed.HistoryKey) || len(confirmed.GrantHistory) != 2 || confirmed.Handoff == nil || *confirmed.Handoff != live.Proof {
		t.Fatal("missing signed continuity")
	}
	write(confirmed)
	must(CheckWriterConfirmation(dir, r.Root, w.NodeID, w.Generation))
	other, signer, err := ed25519.GenerateKey(nil)
	must(err)
	confirmed.HistoryKey = other
	for i := range confirmed.GrantHistory {
		must(confirmed.GrantHistory[i].Sign(signer))
	}
	write(confirmed)
	if CheckWriterConfirmation(dir, r.Root, w.NodeID, w.Generation) == nil {
		t.Fatal("substituted history key")
	}
	must(os.WriteFile(filepath.Join(dir, "writer-ingress.json"), auto, 0600))
	h.close()
	h = nil
	recovered, err := src.load(false)
	must(err)
	if recovered.initial.receiver != nil || recovered.initial.arm != nil || recovered.initial.gate == nil {
		t.Fatal("unexpected recovered writer mode")
	}
}
