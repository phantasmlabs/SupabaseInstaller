package nodeapi

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hapki"
)

func TestPrepareNextTermPair(t *testing.T) {
	dir, d := takeoverFixture(t, false, true)
	root, writer := t.TempDir(), t.TempDir()
	if err := os.Chmod(writer, 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"NODE_HA_STANDBY_IMAGE", "NODE_HA_ETCD_IMAGE"} {
		t.Setenv(key, "sha256:"+strings.Repeat("a", 64))
	}
	pub, priv, _ := ed25519.GenerateKey(nil)
	q := d.Replica.Request
	q.Action, q.Target, q.Leader = "ready", "B", "B"
	c := WriterIngressConfig{Switch: q, Previous: d.Previous, GrantKey: pub, GrantPort: 9443, GrantClientSHA256: strings.Repeat("a", 64), Listen: netip.MustParseAddr("10.0.0.3"), Database: netip.MustParseAddr("10.0.0.4"), Limit: 3}
	put := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(writer, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := hapki.Issue(d.Previous.Scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Clear()
	for _, file := range []string{"server.crt", "server.key", "client-ca.crt"} {
		put("grant-"+file, keys.Members[1].Etcd[file])
	}
	base, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	put("writer-ingress.json", base)
	src := writerSource{writer, root, d.NodeID, d.Generation}
	h, err := src.acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	next := d.Previous
	next.Seat, next.Revision, next.Timeline, next.Lease = "C", 41, 4, 9007199254740993
	start := time.Now().UTC().Add(-time.Minute)
	g := hapgprimary.WriterGrant{Strict: true, Generation: d.Generation, Manifest: q.DCS.Workspace.ManifestSHA256, IssuedAt: start, ExpiresAt: start.Add(time.Second), Proof: hapgprimary.HandoffEvidence{Previous: d.Previous, Current: next, OldWriterIsolated: true, Synchronous: true, FlushLSN: 150, ReplayLSN: 150, ReplayTimeline: d.Previous.Timeline}}
	if err := g.Sign(priv); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(b []byte) ([]byte, error) {
		return PrepareNextTerm(writer, dir, root, d.NodeID, "10.0.0.3:9000", d.Generation, b)
	}
	data, err := prepare(raw)
	if err != nil {
		t.Fatal(err)
	}
	var bundle struct {
		Writer   WriterIngressConfig `json:"writer"`
		Takeover jsontext.Value      `json:"takeover"`
	}
	var fields map[string]map[string]jsontext.Value
	if json.Unmarshal(data, &fields) != nil {
		t.Fatal("invalid bundle")
	}
	for _, k := range []string{"grantKey", "grantPort", "grantClientSHA256", "handoff"} {
		if _, ok := fields["writer"][k]; ok {
			t.Fatal("installer forbids", k)
		}
	}
	var doc takeoverDocument
	if json.Unmarshal(data, &bundle) != nil || json.Unmarshal(bundle.Takeover, &doc) != nil || doc.Replica == nil {
		t.Fatal("invalid proposal")
	}
	check := func(takeover, writerConfig jsontext.Value) error {
		request, err := json.Marshal(map[string]jsontext.Value{"handoff": raw, "takeover": takeover, "writer": writerConfig})
		if err != nil {
			t.Fatal(err)
		}
		return VerifyNextTerm(writer, dir, root, d.NodeID, "10.0.0.3:9000", d.Generation, request)
	}
	if err := check(bundle.Takeover, fieldsValue(t, fields["writer"])); err != nil {
		t.Fatal(err)
	}
	changed := fields["writer"]
	changed["limit"] = jsontext.Value("100")
	if check(bundle.Takeover, fieldsValue(t, changed)) == nil {
		t.Fatal("modified writer accepted")
	}
	w := bundle.Writer
	if doc.Previous != next || w.Previous != next || doc.Replica.Request.ID != w.Switch.ID || doc.Replica.Request.Epoch != w.Switch.Epoch || w.Switch.Epoch <= q.Epoch || len(w.GrantHistory) != 1 || w.GrantPort != 0 || w.GrantKey != nil || w.GrantClientSHA256 != "" || doc.Replica.Request.Leader != "C" {
		t.Fatal("inconsistent installer inputs")
	}
	w.GrantKey, w.GrantPort, w.GrantClientSHA256 = c.GrantKey, c.GrantPort, c.GrantClientSHA256
	full, _ := json.Marshal(w)
	pin, err := src.parse(full)
	if err != nil || !h.canAdvance(pin, h.pin) {
		t.Fatal("cannot install proposed pair", err)
	}
	g.Signature[0] ^= 1
	forged, _ := json.Marshal(g)
	for _, invalid := range [][]byte{forged, append(raw, '{'), bytes.Repeat([]byte(" "), 16385)} {
		if b, err := prepare(invalid); err == nil || len(b) != 0 {
			t.Fatal("invalid evidence produced output")
		}
	}
	current, err := readWriterConfig(writer)
	if err != nil || !bytes.Equal(current, base) || !h.valid() {
		t.Fatal("mutated active registration")
	}
}

func fieldsValue(t *testing.T, v map[string]jsontext.Value) jsontext.Value {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
