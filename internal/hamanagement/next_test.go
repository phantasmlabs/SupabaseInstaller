package hamanagement

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/nodeidentity"
)

func TestPrepareNextTerm(t *testing.T) {
	dir, d, _ := fixture(t)
	old, err := credentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	var r nextRequest
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	witness, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	before := d.Target.Previous
	after := before
	after.Seat, after.Lease, after.Revision, after.Timeline = "A", 9007199254740993, 53, 7
	start := time.Now().UTC().Add(-time.Minute)
	r.Handoff = hapgprimary.WriterGrant{
		Proof:    hapgprimary.HandoffEvidence{Previous: before, Current: after, ReplayTimeline: before.Timeline, FlushLSN: 133, ReplayLSN: 133, Synchronous: true, OldWriterIsolated: true},
		Manifest: strings.Repeat("a", 64), Strict: true, Generation: 2, IssuedAt: start, ExpiresAt: start.Add(time.Second),
	}
	sign := func(g *hapgprimary.WriterGrant) {
		t.Helper()
		if err := g.Sign(key); err != nil {
			t.Fatal(err)
		}
	}
	sign(&r.Handoff)
	p := &r.Plan
	p.GrantKey, p.Manifest, p.Generation, p.Strict = pub, r.Handoff.Manifest, 2, new(true)
	p.Seat, p.Host, p.Volume = "A", "node-a", "pg-a"
	p.Peers = []nextEndpoint{{Address: "10.0.0.4:9443", PeerSHA256: strings.Repeat("b", 64)}}
	w := &r.Witness
	w.Target = hapgprimary.PowerTarget{Previous: after, Host: p.Host, Volume: p.Volume}
	w.Management = nextEndpoint{d.Address, "dcs-a", nodeidentity.Fingerprint(old.tls.Certificates[0].Leaf.Raw)}
	w.ExpiresAt, w.Peers, w.Witness = time.Now().UTC().Add(30*time.Minute), p.Peers, witness
	w.DCSMember, w.DCSHosts = "dcs-a", map[string]string{"dcs-a": "10.0.0.1", "dcs-b": "10.0.0.2", "dcs-c": "10.0.0.3"}
	raw := encode(t, r)
	out, err := PrepareNextTerm(dir, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := d
	want.Target = w.Target
	if !bytes.Equal(out, encode(t, want)) || old.verify() != nil {
		t.Fatal("unexpected proposal or changed enrollment")
	}
	reject := func(raw []byte) {
		t.Helper()
		if out, err := PrepareNextTerm(dir, bytes.NewReader(raw)); err == nil || out != nil {
			t.Fatal("unsafe management proposal")
		}
	}
	reject(append(raw, '}'))
	reject(append(raw, bytes.Repeat([]byte(" "), 128<<10)...))
	reject(bytes.Replace(raw, []byte(`"plan":`), []byte(`"plan":{},"plan":`), 1))
	reject(bytes.Replace(raw, []byte(`"plan":`), []byte(`"clientSHA256":"other","plan":`), 1))
	for name, edit := range map[string]func(*nextRequest){
		"old lease": func(x *nextRequest) { x.Handoff.Proof.Previous.Lease++; sign(&x.Handoff) },
		"future grant": func(x *nextRequest) {
			x.Handoff.IssuedAt = x.Handoff.IssuedAt.Add(time.Hour)
			x.Handoff.ExpiresAt = x.Handoff.ExpiresAt.Add(time.Hour)
			sign(&x.Handoff)
		},
		"forged grant":    func(x *nextRequest) { x.Handoff.Signature[0] ^= 1 },
		"key":             func(x *nextRequest) { x.Plan.GrantKey[0] ^= 1 },
		"key reuse":       func(x *nextRequest) { x.Plan.GrantKey = x.Witness.Witness },
		"generation":      func(x *nextRequest) { x.Plan.Generation++ },
		"manifest":        func(x *nextRequest) { x.Plan.Manifest = strings.Repeat("d", 64) },
		"strict missing":  func(x *nextRequest) { x.Plan.Strict = nil },
		"strict mismatch": func(x *nextRequest) { x.Plan.Strict = new(false) },
		"target seat":     func(x *nextRequest) { x.Plan.Seat = "B" },
		"target lease":    func(x *nextRequest) { x.Witness.Target.Previous.Lease++ },
		"host mismatch":   func(x *nextRequest) { x.Witness.Target.Host = "other" },
		"volume mismatch": func(x *nextRequest) { x.Plan.Volume = "other" },
		"reused disk":     func(x *nextRequest) { x.Plan.Volume, x.Witness.Target.Volume = d.Target.Volume, d.Target.Volume },
		"reused host":     func(x *nextRequest) { x.Plan.Host, x.Witness.Target.Host = d.Target.Host, d.Target.Host },
		"endpoint":        func(x *nextRequest) { x.Witness.Management.Address = "10.0.0.1:4433" },
		"leaf":            func(x *nextRequest) { x.Witness.Management.PeerSHA256 = d.ClientSHA256 },
		"server name":     func(x *nextRequest) { x.Witness.Management.ServerName = "dcs-c" },
		"peers":           func(x *nextRequest) { x.Witness.Peers[0].Address = "10.0.0.5:9443" },
		"expired witness": func(x *nextRequest) { x.Witness.ExpiresAt = start },
		"missing dcs":     func(x *nextRequest) { delete(x.Witness.DCSHosts, "dcs-b") },
	} {
		t.Run(name, func(t *testing.T) {
			var changed nextRequest
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			edit(&changed)
			reject(encode(t, changed))
		})
	}
	put(t, dir, "management.json", out)
	next, err := credentials(dir)
	if err != nil || next.document != want {
		t.Fatal("invalid generated credentials", err)
	}
	reject(raw)
}
