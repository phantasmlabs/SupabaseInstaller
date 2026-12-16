//go:build integration

package hapgprimary

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

// Start three provisioner node daemons with independent mTLS identities and
// durable authorization directories. The lab build adapts the host Docker
// probes and backend addresses only (scripts/ha-lab/joint_agent.py).
func startJointIngress(t *testing.T, _ *http.Client, prev LeaderTerm, pub ed25519.PublicKey, paths [2]string, pair tls.Certificate, ca []byte) [2]WriterGrantPeer {
	t.Helper()
	iface, e := net.InterfaceByName("eth0")
	vacancyMust(t, e)
	addresses, e := iface.Addrs()
	vacancyMust(t, e)
	var ip netip.Addr
	for _, a := range addresses {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && p.Addr().IsPrivate() {
			ip = p.Addr()
		}
	}
	if !ip.IsValid() {
		t.Fatal("private DB container address missing")
	}
	var agents [2]WriterGrantPeer
	a := requestsForTerm(t, "B", [2]string{"A", "C"})[0]
	bc := requestsForTerm(t, "A", [2]string{"B", "C"})
	for i, q := range []contracts.HASwitchRequest{a, bc[0], bc[1]} {
		w := &q.DCS.Workspace
		q.Action, q.SystemID, q.Leader, q.Target = "ready", prev.SystemID, w.Seat, w.Seat
		for j := range w.Placements {
			w.Placements[j].WriterPort = 6401 + j
		}
		files, e := w.Files()
		vacancyMust(t, e)
		w.SHA256 = contracts.HAWorkspaceDigest(files)
		if !q.ValidAt(time.Now()) {
			t.Fatal("agent switch fixture")
		}
		state, root := t.TempDir(), t.TempDir()
		vacancyMust(t, os.Chmod(state, 0700))
		writer := state
		address := netip.AddrPortFrom(ip, uint16(6501+i)).String()
		identity, e := nodeidentity.NewAgent(w.NodeID, address, time.Now())
		vacancyMust(t, e)
		manager, e := nodeidentity.NewManager(w.NodeID, w.Generation, time.Now())
		vacancyMust(t, e)
		save := func(file string, data any) {
			raw, e := json.Marshal(data)
			vacancyMust(t, e)
			vacancyMust(t, os.WriteFile(file, raw, 0600))
		}
		grant := nodeidentity.Grant{NodeID: w.NodeID, Generation: w.Generation, ManagerCertificate: manager.Certificate}
		save(state+"/active.json", map[string]any{"id": w.NodeID, "address": address, "identity": identity, "grant": grant})
		probe, e := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
		vacancyMust(t, e)
		vacancyMust(t, os.WriteFile(state+"/probe.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: probe}), 0600))
		vacancyMust(t, os.WriteFile(state+"/probe.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), 0600))
		vacancyMust(t, os.WriteFile(state+"/ca.crt", ca, 0600))
		cfg := map[string]any{"switch": q, "previous": prev, "listen": ip, "database": ip, "limit": w.MaxConnections}
		if i != 0 {
			writer = filepath.Dir(paths[i-1])
			bundle, e := hapki.Issue(prev.Scope, time.Now())
			vacancyMust(t, e)
			defer bundle.Clear()
			srv := bundle.Members[i].Etcd
			for _, name := range []string{"server.crt", "server.key", "client-ca.crt"} {
				vacancyMust(t, os.WriteFile(writer+"/grant-"+name, srv[name], 0600))
			}
			target, e := tls.X509KeyPair(srv["server.crt"], srv["server.key"])
			vacancyMust(t, e)
			client, e := tls.X509KeyPair(bundle.Probe["client.crt"], bundle.Probe["client.key"])
			vacancyMust(t, e)
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(bundle.Probe["server-ca.crt"]) {
				t.Fatal("agent grant roots")
			}
			port := uint16(6601 + i)
			cfg["grantPort"], cfg["grantKey"], cfg["grantClientSHA256"] = port, pub, nodeidentity.Fingerprint(client.Certificate[0])
			peer := RemoteFencePeer{Previous: prev, Address: netip.AddrPortFrom(ip, port), ServerName: "dcs-" + w.NodeID, Roots: pool, Identity: client, PeerSHA256: sha256.Sum256(target.Certificate[0]), ExpiresAt: q.DCS.Trust.ExpiresAt}
			agents[i-1] = WriterGrantPeer{TLS: peer, Seat: w.Seat, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true, Key: pub}
		}
		save(writer+"/writer-ingress.json", cfg)
		image := "sha256:" + strings.Repeat("a", 64)
		cmd := exec.Command("/tmp/joint-agent")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SBI_JOINT_FAULT=" + os.Getenv("SBI_JOINT_FAULT"), "PROVISIONER_MODE=node", "NODE_ACTION=serve", "NODE_RUNTIME=enabled", "NODE_STATE_DIR=" + state, "NODE_PROJECT_ROOT=" + root, "NODE_READY_FILE=" + state + "/ready", "NODE_HA_WRITER_INGRESS=1", "PROVISIONER_IMAGE_REF=" + image, "NODE_HA_ETCD_IMAGE=" + image, "NODE_HA_PRIMARY_IMAGE=" + image, "NODE_HA_STANDBY_IMAGE=" + image, "NODE_HA_SEED_IMAGE=" + image}
		if i != 0 {
			cmd.Env = append(cmd.Env, "NODE_HA_WRITER_DIR="+writer)
		}
		cmd.Stderr = os.Stderr
		vacancyMust(t, cmd.Start())
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() {
			if cmd.Process.Signal(syscall.SIGTERM) == nil {
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					cmd.Process.Kill()
					<-done
					t.Errorf("Agent %s shutdown timeout", w.Seat)
				}
			}
		})
		for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(30 * time.Millisecond) {
			if data, e := os.ReadFile(state + "/ready"); e == nil && string(data) == "ready\n" {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("Agent %s exited before ready: %v", w.Seat, err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("Agent %s readiness timeout", w.Seat)
			}
		}
		tlsCfg, e := nodeidentity.PeerTLS(w.NodeID, address, w.Generation, manager, identity.Certificate, false, time.Now())
		vacancyMust(t, e)
		verify := func() error {
			c := http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg, DisableKeepAlives: true}, Timeout: 2 * time.Second}
			response, e := c.Get("https://" + address + nodeidentity.HeartbeatPath)
			if e != nil {
				return e
			}
			defer response.Body.Close()
			var h nodeidentity.Heartbeat
			if response.StatusCode != 200 || json.NewDecoder(response.Body).Decode(&h) != nil || h.NodeID != w.NodeID || h.Generation != w.Generation {
				return fmt.Errorf("invalid heartbeat for %s", w.Seat)
			}
			return nil
		}
		vacancyMust(t, verify())
		t.Cleanup(func() {
			if t.Failed() {
				return
			}
			if err := verify(); err != nil {
				t.Errorf("Agent %s lost after handoff: %v", w.Seat, err)
				return
			}
			if i != 0 {
				archive := fmt.Sprintf("%s/.writer-ingress/grant-%d.json", writer, prev.Revision)
				raw, err := os.ReadFile(archive)
				var g WriterGrant
				if i == 1 {
					if err != nil || json.Unmarshal(raw, &g) != nil || g.Verify(pub, g.IssuedAt) != nil || g.Proof.Previous != prev || g.Proof.Current.Seat != "B" {
						t.Error("missing Agent B signed history")
						return
					}
				} else if !os.IsNotExist(err) {
					t.Error("unexpected Agent C grant history")
					return
				}
			}
			t.Logf("Agent %s mTLS heartbeat after handoff, grant history checked", w.Seat)
		})
		t.Logf("Agent %s daemon pid=%d mTLS heartbeat ready", w.Seat, cmd.Process.Pid)
	}
	return agents
}
