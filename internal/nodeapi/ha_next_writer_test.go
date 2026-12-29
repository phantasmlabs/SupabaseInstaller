package nodeapi

import (
	"bytes"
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

func TestNextWriterConfig(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		name := "ordinary"
		if replacement {
			name = "replacement"
		}
		t.Run(name, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			q, r, leader := replacementEnrollment(t)
			if !replacement {
				r.Root = t.TempDir()
			}
			w := q.DCS.Workspace
			q.Action, q.Leader, q.Target = "ready", w.Seat, w.Seat
			dir := t.TempDir()
			must(os.Chmod(dir, 0700))
			src := writerSource{dir, r.Root, w.NodeID, w.Generation}
			pub, key, err := ed25519.GenerateKey(nil)
			must(err)
			cfg := WriterIngressConfig{Switch: q, Previous: leader, GrantKey: pub, Listen: netip.MustParseAddr("10.0.0.1"), Database: netip.MustParseAddr("10.0.0.2"), Limit: 3}
			path := filepath.Join(dir, "writer-ingress.json")
			raw, err := json.Marshal(cfg)
			must(err)
			must(os.WriteFile(path, raw, 0600))
			grant := func(from hapgprimary.LeaderTerm, seat string, lsn uint64) hapgprimary.WriterGrant {
				t.Helper()
				to := from
				to.Seat, to.Revision, to.Lease, to.Timeline = seat, from.Revision+20, from.Lease+20, from.Timeline+1
				now := time.Now().UTC().Add(-time.Minute)
				g := hapgprimary.WriterGrant{Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true, IssuedAt: now, ExpiresAt: now.Add(time.Second), Proof: hapgprimary.HandoffEvidence{Previous: from, Current: to, ReplayTimeline: from.Timeline, Synchronous: true, OldWriterIsolated: true, ReplayLSN: lsn, FlushLSN: lsn}}
				must(g.Sign(key))
				return g
			}
			first := grant(leader, "C", 125)
			id := strings.Repeat("e", 32)
			reject := func(g hapgprimary.WriterGrant, op string, epoch int64) {
				t.Helper()
				if _, out, err := nextWriterConfig(dir, r.Root, w.NodeID, w.Generation, g, op, epoch); err == nil || out != nil {
					t.Fatal("unexpected proposal")
				}
			}
			reject(first, id, q.Epoch+1)
			if _, err := os.Stat(filepath.Join(dir, writerHistory)); !os.IsNotExist(err) {
				t.Fatal("history created by preview")
			}
			h, err := src.acquire()
			must(err)
			defer func() {
				if h != nil {
					h.close()
				}
			}()
			reject(first, id, q.Epoch)
			reject(first, q.ID, q.Epoch+1)
			reject(grant(leader, "B", 125), id, q.Epoch+1)
			reject(grant(first.Proof.Current, "A", 135), id, q.Epoch+1)
			wrong := first
			_, other, err := ed25519.GenerateKey(nil)
			must(err)
			must(wrong.Sign(other))
			reject(wrong, id, q.Epoch+1)
			if replacement {
				reject(grant(leader, "C", 118), id, q.Epoch+1)
			}
			must(os.WriteFile(path, append(raw, ' '), 0600))
			reject(first, id, q.Epoch+1)
			must(os.WriteFile(path, raw, 0600))
			next, proposal, err := nextWriterConfig(dir, r.Root, w.NodeID, w.Generation, first, id, q.Epoch+1)
			must(err)
			if next.Previous != first.Proof.Current || next.Switch.ID != id || next.Switch.Epoch != q.Epoch+1 || next.Switch.Leader != w.Seat || len(next.GrantHistory) != 1 || !next.GrantKey.Equal(pub) {
				t.Fatal("invalid first proposal")
			}
			current, err := os.ReadFile(path)
			must(err)
			if !h.valid() || !bytes.Equal(raw, current) {
				t.Fatal("preview mutated enrollment")
			}
			h.close()
			h = nil
			must(os.WriteFile(path, proposal, 0600))
			h, err = src.acquire()
			must(err)
			second := grant(next.Previous, "A", 150)
			id = strings.Repeat("f", 32)
			last, b, err := nextWriterConfig(dir, r.Root, w.NodeID, w.Generation, second, id, q.Epoch+2)
			must(err)
			want := 1
			if replacement {
				want = 2
			}
			if len(last.GrantHistory) != want || !bytes.Equal(last.GrantHistory[want-1].Signature, second.Signature) || replacement && !bytes.Equal(last.GrantHistory[0].Signature, first.Signature) {
				t.Fatal("wrong history prefix")
			}
			parsed, err := src.parse(b)
			must(err)
			if !h.canAdvance(parsed, h.pin) {
				t.Fatal("proposal failed startup checks")
			}
			successor := filepath.Join(dir, writerHistory, h.pin.successorFile())
			proof, err := json.Marshal(grant(next.Previous, "B", 150).Proof)
			must(err)
			must(os.WriteFile(successor, proof, 0600))
			reject(second, id, q.Epoch+2)
			must(os.Remove(successor))
			must(h.revoke())
			reject(second, id, q.Epoch+2)
		})
	}
}
