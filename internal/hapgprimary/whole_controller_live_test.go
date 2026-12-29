//go:build integration

package hapgprimary

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"net/netip"
	"os"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

// Generate an enrollment only. The unmodified provisioner process owns the
// controller directory, the DCS transaction and all writer renewals.
func (c wholeControl) configure(t *testing.T, in wholeInput) {
	const dir = "/tmp/takeover/"
	write := func(path string, b []byte) { vacancyMust(t, os.WriteFile(path, b, 0600)) }
	save := func(name string, v any) { write(wholeRoot+name+".json", wholeJSON(t, v)) }
	client := func(prefix string, files map[string][]byte) {
		for _, name := range []string{"client.crt", "client.key", "server-ca.crt"} {
			write(dir+prefix+"-"+name, files[name])
		}
	}
	fp := func(files map[string][]byte, role string) [32]byte {
		pair, e := tls.X509KeyPair(files[role+".crt"], files[role+".key"])
		vacancyMust(t, e)
		return sha256.Sum256(pair.Certificate[0])
	}
	endpoint := func(addr netip.AddrPort, name string, hash [32]byte) map[string]string {
		return map[string]string{"address": addr.String(), "serverName": name, "peerSHA256": hex.EncodeToString(hash[:])}
	}
	expiry := time.Now().UTC().Add(8 * time.Minute).Truncate(time.Second)
	addr := netip.AddrPortFrom(in.Probe, 6801)
	if len(in.Witness) == 0 {
		fence, e := hapki.Issue(c.Previous.Scope, time.Now())
		vacancyMust(t, e)
		defer fence.Clear()
		srv := fence.Members[0].Etcd
		save("fence", wholeFenceConfig{Previous: c.Previous, Address: addr, ClientCA: srv["client-ca.crt"], Cert: srv["server.crt"], Key: srv["server.key"], Pin: fp(fence.Probe, "client"), Expires: expiry, Witness: c.Witness})
		client("fence", fence.Probe)
		write(wholeRoot+"fence-pin", fpBytes(fp(srv, "server")))
		return
	}
	pin, err := os.ReadFile(wholeRoot + "fence-pin")
	vacancyMust(t, err)
	f := wholeReplicaTLS{Address: addr, ServerName: "dcs-a", Pin: [32]byte(pin)}
	read := func(name string) []byte { b, e := os.ReadFile(name); vacancyMust(t, e); return b }
	f.CA = read(dir + "fence-server-ca.crt")
	f.Cert = read(dir + "fence-client.crt")
	f.Key = read(dir + "fence-client.key")
	for _, name := range []string{"client.crt", "client.key", "server-ca.crt"} {
		write(dir+"dcs-"+name, read("/opt/lab/tls/"+name))
	}
	sample, e := hapki.Issue(c.Previous.Scope, time.Now())
	vacancyMust(t, e)
	defer sample.Clear()
	client("sample", sample.Probe)
	client("grant", c.Endpoints[1].Client)
	write(dir+"grant-signer.key", []byte(base64.StdEncoding.EncodeToString(c.Signing.Seed())))
	var peers []any
	for i := 1; i <= 2; i++ {
		ep := c.Endpoints[i]
		q := ep.Switch
		q.Action, q.Leader, q.Target = "inspect", "A", "A"
		host := netip.MustParseAddrPort(ep.Address).Addr()
		server := sample.Members[i].Etcd
		s := wholeReplicaTLS{Address: netip.AddrPortFrom(host, uint16(6701+i)), CA: server["client-ca.crt"], Cert: server["server.crt"], Key: server["server.key"], Pin: fp(sample.Probe, "client")}
		save("sample-"+q.DCS.Workspace.Seat, wholeReplicaConfig{Previous: c.Previous, Request: q, Witness: in.Witness, Server: s, Fence: f})
		name := "dcs-" + q.DCS.Workspace.NodeID
		peers = append(peers, map[string]any{"request": q, "sample": endpoint(s.Address, name, fp(server, "server")), "writer": endpoint(netip.AddrPortFrom(host, uint16(6601+i)), name, ep.Fingerprint)})
	}
	const id = "controller"
	address := netip.AddrPortFrom(in.Probe, 6802).String()
	agent, e := nodeidentity.NewAgent(id, address, time.Now())
	vacancyMust(t, e)
	manager, e := nodeidentity.NewManager(id, 1, time.Now())
	vacancyMust(t, e)
	write("/tmp/controller-state/active.json", wholeJSON(t, map[string]any{"id": id, "address": address, "identity": agent, "grant": nodeidentity.Grant{NodeID: id, Generation: 1, ManagerCertificate: manager.Certificate}}))
	write(dir+"takeover.json", wholeJSON(t, map[string]any{"role": "controller", "nodeId": id, "generation": 1, "previous": c.Previous, "expiresAt": expiry, "dcsMember": "dcs-b", "dcsHosts": in.Hosts, "witness": in.Witness, "fence": endpoint(f.Address, f.ServerName, f.Pin), "standbys": peers}))
}
func fpBytes(pin [32]byte) []byte { return pin[:] }
