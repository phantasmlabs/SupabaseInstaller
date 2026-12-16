package nodeapi

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hapki"
)

func testGrantReceiver(t *testing.T, c WriterIngressConfig, root string) {
	dir := t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	w := c.Switch.DCS.Workspace
	certs, e := hapki.Issue(w.Scope, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	defer certs.Clear()
	files := certs.Members[0].Etcd
	client := certs.Probe
	identity, e := tls.X509KeyPair(client["client.crt"], client["client.key"])
	if e != nil {
		t.Fatal(e)
	}
	server, e := tls.X509KeyPair(files["server.crt"], files["server.key"])
	if e != nil {
		t.Fatal(e)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(client["server-ca.crt"]) {
		t.Fatal("invalid roots")
	}
	l, e := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		t.Fatal(e)
	}
	addr := l.Addr().(*net.TCPAddr).AddrPort()
	l.Close()
	pub, priv, _ := ed25519.GenerateKey(nil)
	current := c.Previous
	current.Lease++
	current.Timeline++
	current.Revision += 2
	c.Previous.Seat = "A"
	c.GrantPort, c.GrantKey = addr.Port(), pub
	c.GrantClientSHA256 = fmt.Sprintf("%x", sha256.Sum256(identity.Certificate[0]))
	raw, e := json.Marshal(c)
	if e != nil {
		t.Fatal(e)
	}
	put := func(name string, data []byte) {
		t.Helper()
		if e := os.WriteFile(filepath.Join(dir, name), data, 0600); e != nil {
			t.Fatal(e)
		}
	}
	put("writer-ingress.json", raw)
	if _, e := ResumeWriterIngress(dir, root, w.NodeID, w.Generation); e == nil {
		t.Fatal("accepted absent credentials")
	}
	for _, name := range []string{"server.crt", "server.key", "client-ca.crt"} {
		put("grant-"+name, files[name])
	}
	agent, e := ResumeWriterIngress(dir, root, w.NodeID, w.Generation)
	if e != nil {
		t.Fatal(e)
	}
	if e = agent.Start(); e != nil {
		t.Fatal(e)
	}
	defer agent.Close()
	peer := hapgprimary.WriterGrantPeer{TLS: hapgprimary.RemoteFencePeer{Address: addr, ServerName: "dcs-a", Roots: roots, Identity: identity, PeerSHA256: sha256.Sum256(server.Certificate[0]), Previous: c.Previous, ExpiresAt: c.Switch.DCS.Trust.ExpiresAt}, Seat: w.Seat, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true, Key: pub}
	now := time.Now().UTC()
	g := hapgprimary.WriterGrant{Proof: hapgprimary.HandoffEvidence{Previous: c.Previous, Current: current, OldWriterIsolated: true, Synchronous: true, FlushLSN: 43, ReplayLSN: 43, ReplayTimeline: c.Previous.Timeline}, IssuedAt: now, ExpiresAt: now.Add(8 * time.Second), Strict: true, Manifest: w.ManifestSHA256, Generation: w.Generation}
	if e := g.Sign(priv); e != nil {
		t.Fatal(e)
	}
	if e := peer.Deliver(t.Context(), g); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		if _, e := os.Stat(filepath.Join(dir, writerHistory, "successor")); e == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent did not bind successor")
		}
		time.Sleep(25 * time.Millisecond)
	}
	writer := netip.AddrPortFrom(c.Listen, uint16(w.Placements[1].WriterPort))
	// The successor record must be durable before the listener is bound.
	// Wait for both within the original deadline, then require a real rejection.
	dialer := net.Dialer{Deadline: deadline}
	conn, e := dialer.DialContext(t.Context(), "tcp4", writer.String())
	for e != nil && time.Now().Before(deadline) && t.Context().Err() == nil {
		time.Sleep(25 * time.Millisecond)
		conn, e = dialer.DialContext(t.Context(), "tcp4", writer.String())
	}
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, e := conn.Read(make([]byte, 1)); e == nil || os.IsTimeout(e) {
		t.Fatal("grant bypassed local ownership checks")
	}
	agent.Close()
	if peer.Deliver(t.Context(), g) == nil {
		t.Fatal("receiver still running")
	}
}
