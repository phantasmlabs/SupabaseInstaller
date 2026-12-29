//go:build integration

package hapgprimary

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"

	"encoding/json"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

// The probe keeps the signing key and mTLS client keys. Only per-seat files
// leave the probe. A signed witness statement is mandatory for a successor.
const wholeRoot = "/tmp/agent-probe/"

type wholeEndpoint struct {
	Address     string
	Manager     nodeidentity.KeyPair
	Certificate []byte
	Switch      contracts.HASwitchRequest
	Client      map[string][]byte
	Fingerprint [32]byte
}

type wholeControl struct {
	Previous  LeaderTerm
	Witness   ed25519.PublicKey
	Signing   ed25519.PrivateKey
	Endpoints [3]wholeEndpoint
}

type wholeInput struct {
	Probe              netip.Addr
	Hosts              map[string]string
	Addresses          [3]netip.Addr
	Previous, Current  LeaderTerm
	Witness            ed25519.PublicKey
	Payload, Signature []byte
	Grant              WriterGrant
}

func wholeJSON(t *testing.T, v any) []byte {
	b, e := json.Marshal(v)
	vacancyMust(t, e)
	return b
}

func wholeInit(t *testing.T, in wholeInput) {
	prev := in.Previous
	if !prev.valid() || prev.Seat != "A" || len(in.Witness) != ed25519.PublicKeySize {
		t.Fatal("invalid initial state")
	}
	_, key, e := ed25519.GenerateKey(nil)
	vacancyMust(t, e)
	control := wholeControl{Previous: prev, Witness: in.Witness, Signing: key}
	a := requestsForTerm(t, "B", [2]string{"A", "C"})[0]
	bc := requestsForTerm(t, "A", [2]string{"B", "C"})
	bundle, err := hapki.Issue(prev.Scope, time.Now())
	vacancyMust(t, err)
	defer bundle.Clear()
	for i, q := range []contracts.HASwitchRequest{a, bc[0], bc[1]} {
		control.enroll(t, i, q, prev, in.Addresses[i], bundle)
	}
	vacancyMust(t, os.WriteFile(wholeRoot+"control.json", wholeJSON(t, control), 0600))
}

// The original A identity is not reused when a fresh replica replaces it.
func (control *wholeControl) enroll(t *testing.T, i int, q contracts.HASwitchRequest, prev LeaderTerm, ip netip.Addr, bundle *hapki.Bundle) {
	pub := control.Signing.Public().(ed25519.PublicKey)
	if !ip.IsPrivate() || !ip.Is4() {
		t.Fatal("seat address")
	}
	w := &q.DCS.Workspace
	w.Scope, w.ServerID = prev.Scope, strings.TrimPrefix(prev.Scope, "sbi-ha-")
	q.DCS.Trust.Scope, q.DCS.Trust.ServerID = w.Scope, w.ServerID
	q.Action, q.SystemID, q.Leader, q.Target = "ready", prev.SystemID, w.Seat, w.Seat
	for j := range w.Placements {
		w.Placements[j].WriterPort = 6401 + j
	}
	files, e := w.Files()
	vacancyMust(t, e)
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	if !q.ValidAt(time.Now()) {
		t.Fatal("invalid seat configuration")
	}
	address := netip.AddrPortFrom(ip, uint16(6501+i)).String()
	identity, e := nodeidentity.NewAgent(w.NodeID, address, time.Now())
	vacancyMust(t, e)
	manager, e := nodeidentity.NewManager(w.NodeID, w.Generation, time.Now())
	vacancyMust(t, e)
	ep := &control.Endpoints[i]
	ep.Address, ep.Manager, ep.Certificate, ep.Switch = address, manager, identity.Certificate, q
	grant := nodeidentity.Grant{NodeID: w.NodeID, Generation: w.Generation, ManagerCertificate: manager.Certificate}
	out := map[string][]byte{"active.json": wholeJSON(t, map[string]any{"id": w.NodeID, "address": address, "identity": identity, "grant": grant})}
	cfg := map[string]any{"switch": q, "previous": prev, "listen": ip, "database": ip, "limit": w.MaxConnections}
	if w.Seat != prev.Seat {

		srv := bundle.Members[i].Etcd
		for _, name := range []string{"server.crt", "server.key", "client-ca.crt"} {
			out["grant-"+name] = srv[name]
		}
		srvPair, e := tls.X509KeyPair(srv["server.crt"], srv["server.key"])
		vacancyMust(t, e)
		pair, e := tls.X509KeyPair(bundle.Probe["client.crt"], bundle.Probe["client.key"])
		vacancyMust(t, e)
		cfg["grantPort"], cfg["grantKey"], cfg["grantClientSHA256"] = 6601+i, pub, nodeidentity.Fingerprint(pair.Certificate[0])
		ep.Client = make(map[string][]byte)
		for name, data := range bundle.Probe {
			ep.Client[name] = append([]byte(nil), data...)
		}
		ep.Fingerprint = sha256.Sum256(srvPair.Certificate[0])
	}
	out["writer-ingress.json"] = wholeJSON(t, cfg)
	vacancyMust(t, os.WriteFile(wholeRoot+w.Seat+".json", wholeJSON(t, out), 0600))
}

func (c wholeControl) heartbeat(t *testing.T, first int) {
	for _, ep := range c.Endpoints[first:] {
		w := ep.Switch.DCS.Workspace
		cfg, e := nodeidentity.PeerTLS(w.NodeID, ep.Address, w.Generation, ep.Manager, ep.Certificate, false, time.Now())
		vacancyMust(t, e)
		client := http.Client{Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}, Timeout: 2 * time.Second}
		r, e := client.Get("https://" + ep.Address + nodeidentity.HeartbeatPath)
		vacancyMust(t, e)
		var h nodeidentity.Heartbeat
		e = json.NewDecoder(r.Body).Decode(&h)
		r.Body.Close()
		if r.StatusCode != 200 || e != nil || h.NodeID != w.NodeID || h.Generation != w.Generation {
			t.Fatal("invalid heartbeat", w.Seat)
		}
	}
}

func (c wholeControl) witnessed(in wholeInput) (uint64, error) {
	var r struct {
		Scope, Candidate string
		Revision, Lease  int64
		Isolated         bool
		Flush, Replay    uint64
	}
	prev := c.Previous
	if !ed25519.Verify(c.Witness, in.Payload, in.Signature) || json.Unmarshal(in.Payload, &r) != nil || r.Scope != prev.Scope || r.Revision != prev.Revision || r.Lease != prev.Lease || !r.Isolated || r.Candidate != "B" || r.Flush == 0 || r.Replay < r.Flush {
		return 0, ErrOldWriter
	}
	return r.Flush, nil
}

func (c wholeControl) proof(in wholeInput) (HandoffEvidence, error) {
	prev := c.Previous
	flush, e := c.witnessed(in)
	if e != nil || in.Current.Seat != "B" {
		return HandoffEvidence{}, ErrOldWriter
	}
	// Compare only the portion of replay up to the independently witnessed flush.
	h := HandoffEvidence{Previous: prev, Current: in.Current, OldWriterIsolated: true, Synchronous: true, ReplayTimeline: prev.Timeline, ReplayLSN: flush, FlushLSN: flush}
	return h, in.Current.ValidateHandoff(prev, &h, true)
}

func TestWholeAgentPeer(t *testing.T) {
	phase := os.Getenv("SBI_WHOLE_AGENT")
	if phase == "" {
		t.Skip("private whole-node lab only")
	}
	var in wholeInput
	vacancyMust(t, json.NewDecoder(os.Stdin).Decode(&in))
	if phase == "prepare" {
		wholeInit(t, in)
		return
	}
	b, e := os.ReadFile(wholeRoot + "control.json")
	vacancyMust(t, e)
	var c wholeControl
	vacancyMust(t, json.Unmarshal(b, &c))
	switch phase {
	case "replace":
		if !in.Current.valid() || in.Current.Seat != "B" || in.Current.Revision <= c.Previous.Revision || in.Current.Cluster != c.Previous.Cluster || in.Current.Scope != c.Previous.Scope || in.Current.SystemID != c.Previous.SystemID || in.Current.Timeline <= c.Previous.Timeline {
			t.Fatal("wrong replacement anchor")
		}
		old := c.Endpoints[0].Certificate
		bundle, err := hapki.Issue(c.Previous.Scope, time.Now())
		vacancyMust(t, err)
		defer bundle.Clear()
		c.enroll(t, 0, c.Endpoints[0].Switch, in.Current, in.Addresses[0], bundle)
		if string(old) == string(c.Endpoints[0].Certificate) {
			t.Fatal("A reused old identity")
		}
		vacancyMust(t, os.WriteFile(wholeRoot+"control.json", wholeJSON(t, c), 0600))
	case "before":
		c.heartbeat(t, 0)
	case "configure":
		c.configure(t, in)
	case "after":
		c.heartbeat(t, 1)
		g := in.Grant
		if g.Proof.Previous != c.Previous || g.Proof.Current.Seat != "B" || g.Verify(c.Signing.Public().(ed25519.PublicKey), g.IssuedAt) != nil {
			t.Fatal("invalid authorization history")
		}
	default:
		t.Fatalf("unknown probe phase %q", phase)
	}
}

func TestWholeAgentWitness(t *testing.T) {
	pub, key, e := ed25519.GenerateKey(nil)
	vacancyMust(t, e)
	prev := LeaderTerm{Scope: "sbi-ha-" + strings.Repeat("7", 32), SystemID: "14", Seat: "A", Cluster: 3, Lease: 1, Revision: 1, Timeline: 1}
	current := prev
	current.Seat, current.Lease, current.Revision, current.Timeline = "B", 2, 2, 2
	c := wholeControl{Previous: prev, Witness: pub}
	for _, tc := range []struct {
		lease, replay int
		isolated, ok  bool
	}{{1, 100, true, true}, {1, 100, false, false}, {2, 100, true, false}, {1, 99, true, false}} {
		payload := wholeJSON(t, map[string]any{"scope": prev.Scope, "candidate": "B", "lease": tc.lease, "revision": 1, "isolated": tc.isolated, "flush": 100, "replay": tc.replay})
		in := wholeInput{Current: current, Payload: payload, Signature: ed25519.Sign(key, payload)}
		if _, err := c.proof(in); (err == nil) != tc.ok {
			t.Error("unexpected witness decision", tc)
		}
		in.Signature[0] ^= 1
		if _, err := c.proof(in); err == nil {
			t.Error("tampered witness accepted")
		}
	}
}
