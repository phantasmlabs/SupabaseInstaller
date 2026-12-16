package hawitness

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/hamanagement"
	"supabase-manager/internal/hapgprimary"
)

func TestPrepareNextTerm(t *testing.T) {
	dir, state, d, api := fixture(t)
	old, err := load(dir, state)
	if err != nil {
		t.Fatal(err)
	}
	key, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	previous := d.Target.Previous
	current := previous
	current.Seat, current.Timeline, current.Lease, current.Revision = "C", 3, 1<<53+17, 17
	now := time.Now().UTC().Add(-time.Minute)
	r := nextRequest{}
	r.Handoff = hapgprimary.WriterGrant{Proof: hapgprimary.HandoffEvidence{Previous: previous, Current: current, OldWriterIsolated: true, Synchronous: true, ReplayTimeline: previous.Timeline, ReplayLSN: 99, FlushLSN: 99}, Strict: true, Manifest: strings.Repeat("a", 64), Generation: 7, IssuedAt: now, ExpiresAt: now.Add(time.Second)}
	sign := func(g *hapgprimary.WriterGrant) {
		t.Helper()
		if err := g.Sign(priv); err != nil {
			t.Fatal(err)
		}
	}
	sign(&r.Handoff)
	r.Plan.Strict = new(true)
	r.Plan.GrantKey, r.Plan.Manifest, r.Plan.Generation = key, r.Handoff.Manifest, r.Handoff.Generation
	r.Plan.Seat, r.Plan.Host, r.Plan.Volume = "C", "h2", "v2"
	r.Plan.Peers = []endpoint{{"127.0.0.1:4550", "", strings.Repeat("c", 64)}, d.Peers[0]}
	encode := func(x nextRequest) []byte {
		t.Helper()
		b, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	reject := func(raw []byte) {
		t.Helper()
		if out, err := PrepareNextTerm(dir, state, bytes.NewReader(raw)); err == nil || out != nil {
			t.Fatal("invalid evidence produced proposal")
		}
	}
	raw := encode(r)
	reject(raw) // No local signature on record.
	fd, _, err := private(state)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := old.own(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*nextRequest){
		"signature":      func(q *nextRequest) { q.Handoff.Signature[0] ^= 1 },
		"wrong previous": func(q *nextRequest) { q.Handoff.Proof.Previous.Lease++; sign(&q.Handoff) },
		"future": func(q *nextRequest) {
			q.Handoff.IssuedAt = now.Add(time.Hour)
			q.Handoff.ExpiresAt = q.Handoff.IssuedAt.Add(time.Second)
			sign(&q.Handoff)
		},
		"seat":              func(q *nextRequest) { q.Plan.Seat = "A" },
		"manifest":          func(q *nextRequest) { q.Plan.Manifest = strings.Repeat("b", 64) },
		"generation":        func(q *nextRequest) { q.Plan.Generation++ },
		"strict omitted":    func(q *nextRequest) { q.Plan.Strict = nil },
		"strict mismatch":   func(q *nextRequest) { q.Plan.Strict = new(false) },
		"changed key":       func(q *nextRequest) { q.Plan.GrantKey[1] ^= 1 },
		"same host":         func(q *nextRequest) { q.Plan.Host = d.Target.Host },
		"same volume":       func(q *nextRequest) { q.Plan.Volume = d.Target.Volume },
		"missing peers":     func(q *nextRequest) { q.Plan.Peers = nil },
		"duplicate peer":    func(q *nextRequest) { q.Plan.Peers[1] = q.Plan.Peers[0] },
		"address collision": func(q *nextRequest) { q.Plan.Peers[0].Address = d.Management.Address },
	} {
		t.Run(name, func(t *testing.T) {
			var q nextRequest
			if err := json.Unmarshal(raw, &q); err != nil {
				t.Fatal(err)
			}
			mutate(&q)
			reject(encode(q))
		})
	}
	reject(append([]byte(`{"management":{},`), raw[1:]...))
	reject(append([]byte(`{"plan":{},`), raw[1:]...))
	reject(append(raw, bytes.Repeat([]byte(" "), 65536)...))
	out, err := PrepareNextTerm(dir, state, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	expected := d
	expected.Target = hapgprimary.PowerTarget{Previous: current, Host: "h2", Volume: "v2"}
	expected.Peers = r.Plan.Peers
	var actual document
	expectedJSON, err := json.Marshal(expected, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &actual, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	actualJSON, err := json.Marshal(actual, json.Deterministic(true))
	if err != nil || !bytes.Equal(expectedJSON, actualJSON) {
		t.Fatal("changed trust, validity or target", err)
	}
	if _, err := VerifyNextTerm(dir, state, bytes.NewReader(raw)); err == nil {
		t.Fatal("missing management enrollment")
	}
	// Feed the actual witness proposal to management, then use its response
	// to authorize the witness. Both services must agree on the exact target.
	mgmt := t.TempDir()
	if err := os.Chmod(mgmt, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"server.crt", "server.key", "client-ca.crt"} {
		put(t, mgmt, "management-"+file, api.Members[0].Etcd[file])
	}
	oldManagement := managementBinding{Address: d.Management.Address, Target: d.Target, ClientSHA256: fingerprint(api.Probe["client.crt"]), ExpiresAt: d.ExpiresAt}
	initial, err := json.Marshal(oldManagement)
	if err != nil {
		t.Fatal(err)
	}
	put(t, mgmt, "management.json", initial)
	request, err := json.Marshal(map[string]any{"handoff": r.Handoff, "plan": r.Plan, "witness": actual})
	if err != nil {
		t.Fatal(err)
	}
	response, err := hamanagement.PrepareNextTerm(mgmt, bytes.NewReader(request))
	if err != nil {
		t.Fatal("management rejected witness proposal", err)
	}
	bound := r
	if err := json.Unmarshal(response, &bound.Management, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	reject(encode(bound))
	if b, err := VerifyNextTerm(dir, state, bytes.NewReader(encode(bound))); err != nil || !bytes.Equal(b, out) {
		t.Fatal("management binding failed", err)
	}
	for _, edit := range []func(*managementBinding){
		func(m *managementBinding) { m.Address = "127.0.0.1:4555" },
		func(m *managementBinding) { m.ClientSHA256 = d.Management.PeerSHA256 },
		func(m *managementBinding) { m.Target.Host = "different" },
		func(m *managementBinding) { m.Target.Volume = "different" },
		func(m *managementBinding) { m.Target.Previous.Lease++ },
		func(m *managementBinding) { m.ExpiresAt = now },
	} {
		x := bound
		binding := *x.Management
		edit(&binding)
		x.Management = &binding
		if b, err := VerifyNextTerm(dir, state, bytes.NewReader(encode(x))); err == nil || b != nil {
			t.Fatal("management mismatch accepted")
		}
	}
	records, err := os.ReadDir(state)
	if err != nil || len(records) != 1 || records[0].Name() != old.marker || old.verify() != nil || old.guard(fd, false) != nil || Check(dir, state) == nil {
		t.Fatal("proposal altered running enrollment")
	}
	writeDoc(t, dir, actual)
	next, err := load(dir, state)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.own(t.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	writeDoc(t, dir, d)
	reject(raw) // Neither term can be reused.
}
