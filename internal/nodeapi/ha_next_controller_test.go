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

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
)

func TestPrepareNextController(t *testing.T) {
	dir, d := takeoverFixture(t, true, false)
	original, err := LoadTakeoverService(dir, "", d.NodeID, d.Generation)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	leader := d.Previous
	leader.Seat, leader.Timeline, leader.Lease, leader.Revision = "B", 4, 9007199254740993, 30
	start := time.Now().UTC().Add(-time.Minute)
	g := hapgprimary.WriterGrant{Strict: true, Generation: d.Generation, Manifest: d.Standbys[0].Request.DCS.Workspace.ManifestSHA256, IssuedAt: start, ExpiresAt: start.Add(time.Second), Proof: hapgprimary.HandoffEvidence{Previous: d.Previous, Current: leader, OldWriterIsolated: true, Synchronous: true, FlushLSN: 125, ReplayLSN: 125, ReplayTimeline: d.Previous.Timeline}}
	marshal := func(v any) []byte {
		t.Helper()
		b, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	sign := func(g hapgprimary.WriterGrant, priv ed25519.PrivateKey) []byte {
		t.Helper()
		if err := g.Sign(priv); err != nil {
			t.Fatal(err)
		}
		return marshal(g)
	}
	grant := sign(g, original.cfg.Signer)
	peers := []takeoverStandby{d.Standbys[1], d.Standbys[0]}
	for i := range peers {
		q := &peers[i].Request
		q.ID, q.Epoch, q.Leader, q.Target = strings.Repeat(string("ab"[i]), 32), q.Epoch+1, "B", "B"
	}
	a := &peers[1]
	q := &a.Request
	q.StandbyID = ""
	q.DCS.Workspace.Seat, q.DCS.Workspace.NodeID = "A", "a"
	q.DCS.Trust.Seat, q.DCS.Trust.NodeID = "A", "a"
	files, e := q.DCS.Workspace.Files()
	if e != nil {
		t.Fatal(e)
	}
	q.DCS.Workspace.SHA256 = contracts.HAWorkspaceDigest(files)
	a.Sample = takeoverEndpoint{"127.0.0.1:36200", "dcs-a", strings.Repeat("1", 64)}
	a.Writer = takeoverEndpoint{"127.0.0.1:36300", "dcs-a", strings.Repeat("2", 64)}
	prepare := func(g, b []byte) ([]byte, error) { return PrepareNextController(dir, d.NodeID, d.Generation, g, b) }
	proposal, err := prepare(grant, marshal(peers))
	if err != nil {
		t.Fatal(err)
	}
	compact := []any{map[string]any{"request": peers[0].Request}, peers[1]}
	fromPins, err := prepare(grant, marshal(compact))
	if err != nil || !bytes.Equal(fromPins, proposal) {
		t.Fatal("failed to reuse pinned survivor endpoints", err)
	}
	verify := func(doc []byte) error {
		return VerifyNextTerm("", dir, "", d.NodeID, "", d.Generation, []byte(`{"handoff":`+string(grant)+`,"takeover":`+string(doc)+`}`))
	}
	if verify(proposal) != nil || verify(bytes.ReplaceAll(proposal, []byte("9007199254740993"), []byte("9007199254740992"))) == nil {
		t.Fatal("controller activation verification")
	}
	want := d
	want.Standbys, want.Previous = peers, leader
	var got takeoverDocument
	if json.Unmarshal(proposal, &got) != nil || !reflect.DeepEqual(got, want) || original.cfg.Verify() != nil {
		t.Fatal("unexpected proposal or original changed")
	}
	reject := func(g, b []byte) {
		t.Helper()
		if out, err := prepare(g, b); err == nil || len(out) != 0 {
			t.Fatal("unsafe controller accepted")
		}
	}
	_, wrong, _ := ed25519.GenerateKey(nil)
	reject(sign(g, wrong), marshal(peers))
	for _, edit := range []func(*hapgprimary.WriterGrant){
		func(g *hapgprimary.WriterGrant) { g.Proof.Previous.Lease++ },
		func(g *hapgprimary.WriterGrant) { g.Manifest = strings.Repeat("a", 64) },
		func(g *hapgprimary.WriterGrant) { g.Generation++ },
		func(g *hapgprimary.WriterGrant) { g.Strict = false },
		func(g *hapgprimary.WriterGrant) {
			g.IssuedAt = g.IssuedAt.Add(time.Hour)
			g.ExpiresAt = g.ExpiresAt.Add(time.Hour)
		},
	} {
		changed := g
		edit(&changed)
		reject(sign(changed, original.cfg.Signer), marshal(peers))
	}
	for _, edit := range []func([]takeoverStandby){
		func(p []takeoverStandby) { p[0].Request.ID = d.Standbys[0].Request.ID },
		func(p []takeoverStandby) { p[1].Request.Epoch-- },
		func(p []takeoverStandby) { p[0].Sample.Address = "127.0.0.1:5555" },
		func(p []takeoverStandby) { p[0].Writer.PeerSHA256 = strings.Repeat("9", 64) },
		func(p []takeoverStandby) { p[0].Request.StandbyID = strings.Repeat("a", 32) },
		func(p []takeoverStandby) { p[1].Sample.Address = d.Fence.Address },
		func(p []takeoverStandby) { p[0].Sample = takeoverEndpoint{} },
		func(p []takeoverStandby) { p[1].Sample, p[1].Writer = takeoverEndpoint{}, takeoverEndpoint{} },
		func(p []takeoverStandby) { p[1].Writer = d.Standbys[0].Sample },
		func(p []takeoverStandby) { p[1].Writer = p[0].Writer },
		func(p []takeoverStandby) {
			p[1].Request.DCS.Trust.ExpiresAt = p[1].Request.DCS.Trust.ExpiresAt.Add(time.Hour)
		},
		func(p []takeoverStandby) {
			p[0].Request.PrimaryID = strings.Repeat("d", 32)
			p[1].Request.PrimaryID = p[0].Request.PrimaryID
		},
	} {
		changed := append([]takeoverStandby(nil), peers...)
		edit(changed)
		reject(grant, marshal(changed))
	}
	reject(grant, marshal(peers[:1]))
	reject(grant, bytes.Replace(marshal(peers), []byte("[{"), []byte(`[{"witness":"untrusted",`), 1))
	reject(append(grant, '{'), marshal(peers))
	if err := os.WriteFile(filepath.Join(dir, "takeover.json"), proposal, 0600); err != nil {
		t.Fatal(err)
	}
	next, err := LoadTakeoverService(dir, "", d.NodeID, d.Generation)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.cfg.DCS.Previous != leader || !reflect.DeepEqual(next.cfg.Controller.Standbys[0].Request, peers[0].Request) {
		t.Fatal("next enrollment mismatch")
	}
	reject(grant, marshal(peers))

	// Repeat with the original A now surviving a B → C handoff. B needs
	// its standby operation while the survivor retains A's empty standby ID.
	second := g
	second.Proof.Previous, second.Proof.ReplayTimeline = leader, leader.Timeline
	second.Proof.Current.Seat, second.Proof.Current.Timeline = "C", leader.Timeline+1
	second.Proof.Current.Revision, second.Proof.Current.Lease = 44, 53
	third := []takeoverStandby{peers[1], d.Standbys[0]}
	for i := range third {
		q := &third[i].Request
		q.ID, q.Epoch = strings.Repeat(string("cd"[i]), 32), peers[0].Request.Epoch+1
		q.Leader, q.Target = "C", "C"
	}
	thirdRaw, err := prepare(sign(second, next.cfg.Signer), marshal(third))
	if err != nil {
		t.Fatal(err)
	}
	want.Previous, want.Standbys = second.Proof.Current, third
	if json.Unmarshal(thirdRaw, &got) != nil || !reflect.DeepEqual(got, want) || next.cfg.Verify() != nil {
		t.Fatal("second handoff changed identity")
	}

}
