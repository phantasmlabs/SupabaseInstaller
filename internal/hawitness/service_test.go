package hawitness

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

const scope = "sbi-ha-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func bundle(t *testing.T) *hapki.Bundle {
	b, e := hapki.Issue(scope, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(b.Clear)
	return b
}

func put(t *testing.T, dir, name string, b []byte) {
	if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func fingerprint(b []byte) string {
	p, _ := pem.Decode(b)
	return nodeidentity.Fingerprint(p.Bytes)
}

func writeDoc(t *testing.T, dir string, d document) {
	b, e := json.Marshal(d)
	if e != nil {
		t.Fatal(e)
	}
	put(t, dir, "witness.json", b)
}

func fixture(t *testing.T) (string, string, document, *hapki.Bundle) {
	dir, state := t.TempDir(), t.TempDir()
	for _, path := range []string{dir, state} {
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	api, fence := bundle(t), bundle(t)
	for prefix, b := range map[string]*hapki.Bundle{"dcs": bundle(t), "management": api} {
		for _, n := range []string{"client.key", "client.crt", "server-ca.crt"} {
			put(t, dir, prefix+"-"+n, b.Probe[n])
		}
	}
	for _, n := range []string{"server.key", "server.crt", "client-ca.crt"} {
		put(t, dir, "fence-"+n, fence.Members[0].Etcd[n])
	}
	pub, key, e := ed25519.GenerateKey(nil)
	if e != nil {
		t.Fatal(e)
	}
	put(t, dir, "witness.key", []byte(base64.StdEncoding.EncodeToString(key.Seed())))
	d := document{
		Target:    hapgprimary.PowerTarget{Previous: hapgprimary.LeaderTerm{Scope: scope, Seat: "B", SystemID: "123", Cluster: 1, Lease: 12, Revision: 10, Timeline: 2}, Host: "h1", Volume: "v1"},
		DCSMember: "dcs-c", DCSHosts: map[string]string{"dcs-a": "10.0.0.1", "dcs-b": "10.0.0.2", "dcs-c": "10.0.0.3"},
		ExpiresAt: time.Now().Add(time.Hour), Witness: pub,
		Management: endpoint{"127.0.0.1:4545", "dcs-a", fingerprint(api.Members[0].Etcd["server.crt"])},
		Peers:      []endpoint{{"127.0.0.1:4546", "", fingerprint(fence.Probe["client.crt"])}, {"127.0.0.1:4547", "", strings.Repeat("b", 64)}},
	}
	writeDoc(t, dir, d)
	return dir, state, d, api
}

func TestTermJournalAndTamper(t *testing.T) {
	dir, state, d, _ := fixture(t)
	c, e := load(dir, state)
	if e != nil {
		t.Fatal(e)
	}
	if c.own(t.Context(), func() error { return invalid }) == nil || Check(dir, state) != nil {
		t.Fatal("failed challenge consumed enrollment")
	}
	for range 2 {
		if err := c.own(t.Context(), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if Check(dir, state) == nil {
		t.Fatal("restarted after signing")
	}
	d.Target.Host = "substitute"
	d.Target.Previous.Timeline++
	writeDoc(t, dir, d)
	if Check(dir, state) == nil || c.own(t.Context(), func() error { return nil }) == nil {
		t.Fatal("retargeted the same term")
	}
	d.Target.Previous.Seat = "C"
	d.Target.Previous.Lease++
	d.Target.Previous.Revision++
	d.Target.Previous.Timeline++
	writeDoc(t, dir, d)
	if err := Check(dir, state); err != nil {
		t.Fatal(err)
	}
	if os.Chmod(filepath.Join(dir, "witness.key"), 0644) != nil || Check(dir, state) == nil {
		t.Fatal("public signing key material")
	}
}

func TestReplacementWitnessPeer(t *testing.T) {
	dir, state, d, _ := fixture(t)
	// One controller, two samplers and the isolated replacement each have a pin.
	d.Peers = append(d.Peers, endpoint{"127.0.0.1:4550", "", strings.Repeat("7", 64)}, endpoint{"127.0.0.1:4551", "", strings.Repeat("8", 64)})
	writeDoc(t, dir, d)
	if err := Check(dir, state); err != nil {
		t.Fatal(err)
	}
	d.Peers = append(d.Peers, endpoint{"127.0.0.1:4552", "", strings.Repeat("9", 64)})
	writeDoc(t, dir, d)
	if Check(dir, state) == nil {
		t.Fatal("unexpected fifth peer")
	}
}

func TestOfflineRejections(t *testing.T) {
	dir, state, d, _ := fixture(t)
	good := d.Peers[1]
	d.Peers[1] = d.Peers[0]
	writeDoc(t, dir, d)
	if Check(dir, state) == nil {
		t.Fatal("duplicate peer")
	}
	d.Peers[1] = good
	d.DCSHosts["dcs-a"] = "8.8.8.8"
	writeDoc(t, dir, d)
	if Check(dir, state) == nil {
		t.Fatal("public DCS")
	}
	d.DCSHosts["dcs-a"] = "10.0.0.1"
	raw, _ := json.Marshal(d)
	put(t, dir, "witness.json", append([]byte(`{"unknown":1,`), raw[1:]...))
	if Check(dir, state) == nil {
		t.Fatal("unknown field")
	}
}

func TestManagementMTLS(t *testing.T) {
	dir, state, d, api := fixture(t)
	var replay atomic.Bool
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, e := io.ReadAll(r.Body)
		var q query
		if e != nil || json.Unmarshal(raw, &q) != nil || q.Target != d.Target || q.Nonce == "" || r.Method != "POST" || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			w.WriteHeader(400)
			return
		}
		if replay.Load() {
			q.Nonce = "old"
		}
		var body []byte
		switch r.URL.Path {
		case "/internal/v1/ha/power-state":
			body, _ = json.Marshal(reply[hapgprimary.PowerState]{q.Nonce, hapgprimary.PowerState{Target: q.Target, HoldID: "locked", Off: true, RestartBlocked: true, VolumeFenced: true}})
		case "/internal/v1/ha/final-wal":
			body, _ = json.Marshal(reply[hapgprimary.OfflineFlush]{q.Nonce, hapgprimary.OfflineFlush{Target: q.Target, HoldID: q.HoldID, Timeline: 2, LSN: 101}})
		default:
			w.WriteHeader(404)
			return
		}
		w.Write(body)
	}))
	files := api.Members[0].Etcd
	pair, err := tls.X509KeyPair(files["server.crt"], files["server.key"])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(files["client-ca.crt"])
	s.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	s.StartTLS()
	defer s.Close()
	d.Management.Address = s.Listener.Addr().String()
	writeDoc(t, dir, d)
	c, err := load(dir, state)
	if err != nil {
		t.Fatal(err)
	}
	fd, _, e := private(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer unix.Close(fd)
	cred, e := c.tls(fd, "management", false)
	if e != nil {
		t.Fatal(e)
	}
	m, e := newManagement(d.Management, cred)
	if e != nil {
		t.Fatal(e)
	}
	power, e := m.Inspect(t.Context(), d.Target)
	if e != nil || !power.Off {
		t.Fatal("missing power evidence", e)
	}
	wal, e := m.ReadFinalWAL(t.Context(), d.Target, power.HoldID)
	if e != nil || wal.LSN != 101 || wal.HoldID != "locked" {
		t.Fatal("missing WAL", e)
	}
	replay.Store(true)
	if _, e = m.Inspect(t.Context(), d.Target); e == nil {
		t.Fatal("replayed nonce")
	}
	replay.Store(false)
	d.Management.PeerSHA256 = strings.Repeat("c", 64)
	m, e = newManagement(d.Management, cred)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = m.Inspect(t.Context(), d.Target); e == nil {
		t.Fatal("wrong server pin")
	}
}

func TestServiceLifecycle(t *testing.T) {
	dir, state, d, _ := fixture(t)
	var ls []net.Listener
	for i := range d.Peers {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		ls = append(ls, l)
		d.Peers[i].Address = l.Addr().String()
	}
	for _, l := range ls {
		l.Close()
	}
	writeDoc(t, dir, d)
	socket := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenPacket("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	t.Setenv("NOTIFY_SOCKET", socket)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, dir, state) }()
	var buf [64]byte
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, _, err := conn.ReadFrom(buf[:])
	if err != nil || string(buf[:n]) != "READY=1" {
		t.Fatal("missing readiness", err)
	}
	for _, p := range d.Peers {
		conn, e := net.DialTimeout("tcp4", p.Address, time.Second)
		if e != nil {
			t.Fatal(e)
		}
		conn.Close()
	}
	if err := Serve(ctx, dir, state); err == nil {
		t.Fatal("duplicate service")
	}
	cancel()
	if e := <-done; e != nil {
		t.Fatal(e)
	}
}
