package nodeapi

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapgprimary"
)

func TestNextReplicaConfig(t *testing.T) {
	dir, d := takeoverFixture(t, false, true)
	d.Replica.AutoRejoin = true
	file := filepath.Join(dir, "takeover.json")
	put := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	original, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	put(original)
	pub, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	makeWriter := func(d takeoverDocument, seat string) WriterIngressConfig {
		t.Helper()
		q := d.Replica.Request
		w := q.DCS.Workspace
		q.Action, q.Leader, q.Target = "ready", w.Seat, w.Seat
		q.Epoch++
		q.ID = strings.Repeat("9", 32)
		current := d.Previous
		current.Seat = seat
		current.Timeline++
		current.Lease++
		current.Revision += 5
		at := time.Now().UTC().Add(-time.Minute)
		g := hapgprimary.WriterGrant{
			Strict: true, Manifest: w.ManifestSHA256, Generation: w.Generation,
			IssuedAt: at, ExpiresAt: at.Add(time.Second),
			Proof: hapgprimary.HandoffEvidence{Previous: d.Previous, Current: current, OldWriterIsolated: true,
				Synchronous: true, FlushLSN: 63, ReplayLSN: 63, ReplayTimeline: d.Previous.Timeline},
		}
		if err := g.Sign(signer); err != nil {
			t.Fatal(err)
		}
		return WriterIngressConfig{Switch: q, GrantKey: pub, Previous: current, GrantHistory: []hapgprimary.WriterGrant{g}}
	}
	writer := makeWriter(d, "C")
	next, err := nextReplicaConfig(dir, d.NodeID, d.Generation, writer)
	if err != nil {
		t.Fatal(err)
	}
	if current, err := os.ReadFile(file); err != nil || !bytes.Equal(current, original) {
		t.Fatal("proposal overwrote running enrollment")
	}
	put(next)
	loaded, err := LoadTakeoverConfig(dir, d.NodeID, d.Generation)
	if err != nil || loaded.Replica == nil || loaded.DCS.Previous != writer.Previous || loaded.Replica.OnRejoin == nil {
		t.Fatal("invalid proposed enrollment", err)
	}
	var rollback takeoverDocument
	if err := json.Unmarshal(next, &rollback); err != nil {
		t.Fatal(err)
	}
	q := rollback.Replica.Request
	if q.Action != "inspect" || q.ID != writer.Switch.ID || q.Epoch != writer.Switch.Epoch || q.Leader != "C" || q.Target != "C" {
		t.Fatal("incorrect next sampling request")
	}
	rollback.Previous, rollback.Replica.Request = d.Previous, d.Replica.Request
	if !reflect.DeepEqual(rollback, d) {
		t.Fatal("proposal changed trust or deployment")
	}
	reject := func(t *testing.T, dir string, c WriterIngressConfig) {
		t.Helper()
		if got, err := nextReplicaConfig(dir, d.NodeID, d.Generation, c); err == nil || got != nil {
			t.Fatal("unsafe sampler proposal")
		}
	}
	reject(t, dir, writer) // replaying a signed transition against the new term
	put(original)
	reject(t, dir, makeWriter(d, "B"))
	for name, mutate := range map[string]func(*WriterIngressConfig){
		"same operation":  func(c *WriterIngressConfig) { c.Switch.ID = d.Replica.Request.ID },
		"stale epoch":     func(c *WriterIngressConfig) { c.Switch.Epoch-- },
		"different seed":  func(c *WriterIngressConfig) { c.Switch.SeedID = strings.Repeat("a", 32) },
		"missing history": func(c *WriterIngressConfig) { c.GrantHistory = nil },
		"wrong signature": func(c *WriterIngressConfig) { c.GrantHistory[0].Signature[0] ^= 1 },
		"changed lease": func(c *WriterIngressConfig) {
			other := d
			other.Previous.Lease += 10
			*c = makeWriter(other, "C")
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := makeWriter(d, "C")
			mutate(&c)
			reject(t, dir, c)
		})
	}
	combined, controller := takeoverFixture(t, true, true)
	reject(t, combined, makeWriter(controller, "C"))
	if err := os.Remove(filepath.Join(dir, "sample-server.key")); err != nil {
		t.Fatal(err)
	}
	reject(t, dir, writer)
}
