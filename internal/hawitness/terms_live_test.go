//go:build integration

package hawitness

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hamanagement"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hapki"
)

// Each service holds its own open files and state lock. Kill the process,
// not just the listener, so a successful restart cannot use cached state.
func TestWitnessDaemon(t *testing.T) {
	if os.Getenv("HA_WITNESS_TERMS") != "1" || os.Getenv("TERMS_DIR") == "" {
		t.Skip("isolated daemon only")
	}
	if os.Getenv("TERMS_ROLE") == "management" {
		t.Fatal(hamanagement.Serve(t.Context(), os.Getenv("TERMS_DIR")))
	}
	if os.Getenv("TERMS_ROLE") == "consumed" {
		if Serve(t.Context(), os.Getenv("TERMS_DIR"), os.Getenv("TERMS_STATE")) != invalid {
			t.Fatal("expected enrollment refusal")
		}
		return
	}
	t.Fatal(Serve(t.Context(), os.Getenv("TERMS_DIR"), os.Getenv("TERMS_STATE")))
}

// One real member is enough to establish lease history here. Quorum and
// promotion are tested separately. Only the device and controller inputs
// (including the signed handoff) are simulated.
func TestWitnessTerms(t *testing.T) {
	if os.Getenv("HA_WITNESS_TERMS") != "1" {
		t.Skip("run scripts/test-ha-witness-terms.sh")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	it, err := net.InterfaceByName("eth0")
	check(err)
	addresses, err := it.Addrs()
	check(err)
	var ip string
	for _, address := range addresses {
		a, err := netip.ParsePrefix(address.String())
		check(err)
		if a.Addr().Is4() && a.Addr().IsPrivate() {
			ip = a.Addr().String()
		}
	}
	if ip == "" {
		t.Fatal("expected an internal Docker bridge")
	}
	root := t.TempDir()

	b, err := hapki.Issue(scope, time.Now())
	check(err)
	defer b.Clear()
	dir := root + "/tls/"
	check(os.Mkdir(dir, 0700))
	for n, v := range b.Members[1].Etcd {
		check(os.WriteFile(dir+n, v, 0600))
	}
	c, p := "https://"+ip+":2379", "https://127.0.0.1:2380"
	args := []string{"--name=dcs-b", "--data-dir=" + root + "/data", "--initial-cluster=dcs-b=" + p, "--listen-peer-urls=" + p, "--initial-advertise-peer-urls=" + p, "--listen-client-urls=" + c, "--advertise-client-urls=https://dcs-b:2379", "--client-cert-auth=true", "--peer-client-cert-auth=true", "--cert-file=" + dir + "server.crt", "--key-file=" + dir + "server.key", "--trusted-ca-file=" + dir + "client-ca.crt", "--client-cert-file=" + dir + "gateway.crt", "--client-key-file=" + dir + "gateway.key", "--peer-cert-file=" + dir + "peer.crt", "--peer-key-file=" + dir + "peer.key", "--peer-trusted-ca-file=" + dir + "peer-ca.crt"}
	proc := exec.CommandContext(t.Context(), "./etcd", args...)
	check(proc.Start())
	defer func() { proc.Process.Kill(); proc.Wait() }()
	pair, err := tls.X509KeyPair(b.Probe["client.crt"], b.Probe["client.key"])
	check(err)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(b.Probe["server-ca.crt"])
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: "dcs-b", RootCAs: roots, Certificates: []tls.Certificate{pair}}}}
	defer client.CloseIdleConnections()
	type response struct {
		ID     int64 `json:"ID,string"`
		Header struct {
			Cluster  uint64 `json:"cluster_id,string"`
			Revision int64  `json:"revision,string"`
		}
	}
	rpc := func(path string, body map[string]any) response {
		data, _ := json.Marshal(body)
		for end := time.Now().Add(8 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			r, e := client.Post(c+"/v3/"+path, "application/json", bytes.NewReader(data))
			if e != nil {
				if time.Now().After(end) {
					t.Fatal(e)
				}
				continue
			}
			defer r.Body.Close()
			var v response
			if r.StatusCode != 200 || json.NewDecoder(r.Body).Decode(&v) != nil {
				t.Fatal(path, r.StatusCode)
			}
			return v
		}
	}
	var lease int64
	kvPut := func(k, v string) response {
		m := map[string]any{"key": []byte("/service/" + scope + "/" + k), "value": []byte(v)}
		if k == "leader" {
			m["lease"] = strconv.FormatInt(lease, 10)
		}
		return rpc("kv/put", m)
	}
	del := func() response {
		return rpc("kv/deleterange", map[string]any{"key": []byte("/service/" + scope + "/leader")})
	}
	kvPut("initialize", "123")
	kvPut("config", `{"synchronous_mode":true,"synchronous_mode_strict":true,"synchronous_node_count":1}`)

	dir, state, d, api := fixture(t)
	d.DCSMember = "dcs-b"
	d.DCSHosts["dcs-b"] = ip
	for _, n := range []string{"client.key", "client.crt", "server-ca.crt"} {
		put(t, dir, "dcs-"+n, b.Probe[n])
	}
	fence := bundle(t)
	for _, n := range []string{"server.key", "server.crt", "client-ca.crt"} {
		put(t, dir, "fence-"+n, fence.Members[0].Etcd[n])
	}
	d.Peers[0].PeerSHA256 = fingerprint(fence.Probe["client.crt"])
	identity, err := tls.X509KeyPair(fence.Probe["client.crt"], fence.Probe["client.key"])
	check(err)
	fenceRoots := x509.NewCertPool()
	fenceRoots.AppendCertsFromPEM(fence.Probe["server-ca.crt"])
	server, err := tls.X509KeyPair(fence.Members[0].Etcd["server.crt"], fence.Members[0].Etcd["server.key"])
	check(err)
	mgmt := t.TempDir()
	check(os.Chmod(mgmt, 0700))
	for _, n := range []string{"server.key", "server.crt", "client-ca.crt"} {
		put(t, mgmt, "management-"+n, api.Members[0].Etcd[n])
	}
	encode := func(v any) []byte { raw, e := json.Marshal(v); check(e); return raw }
	leader := func(seat string, timeline uint32) hapgprimary.LeaderTerm {
		lease = rpc("lease/grant", map[string]any{"TTL": "60"}).ID
		h := kvPut("leader", "pg-"+strings.ToLower(seat)).Header
		return hapgprimary.LeaderTerm{Scope: scope, Seat: seat, Cluster: h.Cluster, Revision: h.Revision, Lease: lease, Timeline: timeline, SystemID: "123"}
	}
	d.Target.Previous = leader("B", 2)
	writeDoc(t, dir, d)
	put(t, mgmt, "management.json", encode(managementBinding{Address: d.Management.Address, Target: d.Target, ClientSHA256: fingerprint(api.Probe["client.crt"]), ExpiresAt: d.ExpiresAt}))
	start := func(role, path, addr string) func() {
		t.Helper()
		daemon := exec.CommandContext(t.Context(), "./terms", "-test.run=^TestWitnessDaemon$")
		daemon.Env = append(os.Environ(), "TERMS_ROLE="+role, "TERMS_DIR="+path, "TERMS_STATE="+state)
		var log bytes.Buffer
		daemon.Stdout = &log
		daemon.Stderr = &log
		check(daemon.Start())
		stop := func() {
			if daemon.ProcessState == nil {
				daemon.Process.Kill()
				daemon.Wait()
			}
		}
		t.Cleanup(stop)
		for range 100 {
			conn, e := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if e == nil {
				conn.Close()
				return stop
			}
			time.Sleep(20 * time.Millisecond)
		}
		stop()
		t.Fatalf("%s not listening: %s", role, log.String())
		return nil
	}
	pub, key, err := ed25519.GenerateKey(nil)
	check(err)
	for i, candidate := range []string{"C", "A", "B"} {
		previous := d.Target.Previous
		endMgmt := start("management", mgmt, d.Management.Address)
		endWitness := start("witness", dir, d.Peers[0].Address)
		peer := hapgprimary.RemoteFencePeer{Address: netip.MustParseAddrPort(d.Peers[0].Address), ServerName: "dcs-a", Identity: identity, Roots: fenceRoots, PeerSHA256: sha256.Sum256(server.Certificate[0]), Previous: previous, ExpiresAt: d.ExpiresAt}
		probe, e := peer.Probe(d.Witness)
		check(e)
		q := hapgprimary.IsolationChallenge{Previous: previous, Candidate: candidate, DeletedAt: previous.Revision + 1}
		verify := func(accept bool) uint64 {
			t.Helper()
			_, e := rand.Read(q.Nonce[:])
			check(e)
			lsn, _, e := probe(t.Context(), q)
			if accept && (e != nil || lsn != 1<<53+1) || !accept && (e == nil || lsn != 0) {
				t.Fatalf("term %d expected isolation=%v got %d %v", i, accept, lsn, e)
			}
			return lsn
		}
		verify(false)
		q.DeletedAt = del().Header.Revision
		// A missing authority cannot be substituted by a cached result.
		endMgmt()
		verify(false)
		endMgmt = start("management", mgmt, d.Management.Address)
		check(os.WriteFile("/tmp/detached", nil, 0600))
		verify(false)
		check(os.Remove("/tmp/detached"))
		flush := verify(true)
		q.Current = leader(candidate, previous.Timeline+1)
		verify(true)
		endMgmt()
		verify(false)
		endMgmt = start("management", mgmt, d.Management.Address)
		verify(true)
		check(os.WriteFile("/tmp/detached", nil, 0600))
		verify(false)
		check(os.Remove("/tmp/detached"))
		verify(false)
		endWitness()
		endMgmt()
		if Check(dir, state) == nil {
			t.Fatal("consumed witness restarted")
		}
		restart := exec.CommandContext(t.Context(), "./terms", "-test.run=^TestWitnessDaemon$", "-test.timeout=3s")
		restart.Env = append(os.Environ(), "TERMS_ROLE=consumed", "TERMS_DIR="+dir, "TERMS_STATE="+state)
		if out, err := restart.CombinedOutput(); err != nil {
			t.Fatal("consumed term process check", err, string(out))
		}
		t.Logf("term %s -> %s: live leader refused, locked WAL signed, isolation loss latched, restart refused", previous.Seat, candidate)
		if i == 2 {
			break
		}
		r := nextRequest{}
		now := time.Now().UTC()
		r.Handoff = hapgprimary.WriterGrant{Strict: true, Generation: 1, Manifest: strings.Repeat("a", 64), IssuedAt: now, ExpiresAt: now.Add(time.Second), Proof: hapgprimary.HandoffEvidence{Previous: previous, Current: q.Current, OldWriterIsolated: true, Synchronous: true, ReplayTimeline: previous.Timeline, ReplayLSN: flush, FlushLSN: flush}}
		check(r.Handoff.Sign(key))
		r.Plan.GrantKey, r.Plan.Generation, r.Plan.Manifest, r.Plan.Strict = pub, 1, r.Handoff.Manifest, new(true)
		r.Plan.Host, r.Plan.Volume, r.Plan.Seat, r.Plan.Peers = fmt.Sprintf("h%d", i+2), fmt.Sprintf("v%d", i+2), candidate, d.Peers
		proposal, e := PrepareNextTerm(dir, state, bytes.NewReader(encode(r)))
		check(e)
		reply, e := hamanagement.PrepareNextTerm(mgmt, bytes.NewReader(encode(map[string]any{"handoff": r.Handoff, "plan": r.Plan, "witness": json.RawMessage(proposal)})))
		check(e)
		check(json.Unmarshal(reply, &r.Management))
		activated, e := VerifyNextTerm(dir, state, bytes.NewReader(encode(r)))
		check(e)
		check(json.Unmarshal(activated, &d))
		if d.Target.Previous != q.Current {
			t.Fatal("unexpected next term")
		}
		put(t, mgmt, "management.json", reply)
		put(t, dir, "witness.json", activated)
	}
	markers, err := os.ReadDir(state)
	check(err)
	if len(markers) != 3 {
		t.Fatal("expected three distinct term markers")
	}
}
