// Package hawitness runs the independent power and storage isolation witness.
package hawitness

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"net/netip"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/nodeidentity"
)

var invalid = errors.New("HA witness enrollment unavailable, changed or already used")

type endpoint struct {
	Address    string `json:"address"`
	ServerName string `json:"serverName,omitempty"`
	PeerSHA256 string `json:"peerSHA256"`
}

func (e endpoint) validate() (netip.AddrPort, [32]byte, error) {
	a, err := netip.ParseAddrPort(e.Address)
	b, _ := hex.DecodeString(e.PeerSHA256)
	if err != nil || a.String() != e.Address || !a.Addr().Is4() || !(a.Addr().IsPrivate() || a.Addr().IsLoopback()) || a.Port() < 1024 || a.Port() == 5432 || !nodeidentity.ValidFingerprint(e.PeerSHA256) || len(b) != 32 || [32]byte(b) == [32]byte{} {
		return netip.AddrPort{}, [32]byte{}, invalid
	}
	return a, [32]byte(b), nil
}

type document struct {
	Target     hapgprimary.PowerTarget `json:"target"`
	ExpiresAt  time.Time               `json:"expiresAt"`
	DCSMember  string                  `json:"dcsMember"`
	DCSHosts   map[string]string       `json:"dcsHosts"`
	Management endpoint                `json:"management"`
	Peers      []endpoint              `json:"peers"`
	Witness    ed25519.PublicKey       `json:"witness"`
}

type credential struct {
	roots *x509.CertPool
	pair  tls.Certificate
}

type enrollment struct {
	dir, state        string
	configID, stateID unix.Stat_t
	hashes            map[string][32]byte
	expires           time.Time
	marker            string
	managementClient  string
	consumed          bool
	peers             []hapgprimary.RemoteFencePeer
	power             *hapgprimary.PowerWitness
}

func private(path string) (int, unix.Stat_t, error) {
	fd, err := haagentfs.OpenRoot(path)
	var st unix.Stat_t
	if err != nil {
		return -1, st, invalid
	}
	if unix.Fstat(fd, &st) != nil || int(st.Uid) != os.Geteuid() || st.Mode&07777 != 0700 {
		unix.Close(fd)
		return -1, st, invalid
	}
	return fd, st, nil
}

func (c *enrollment) read(fd int, name string) []byte {
	b, e := haagentfs.ReadFile(fd, name, 65536)
	if e != nil || len(b) == 0 {
		return nil
	}
	c.hashes[name] = sha256.Sum256(b)
	return b
}

func (c *enrollment) tls(fd int, prefix string, server bool) (credential, error) {
	role, ca, usage := "client", "server", x509.ExtKeyUsageClientAuth
	if server {
		role, ca, usage = "server", "client", x509.ExtKeyUsageServerAuth
	}
	key := c.read(fd, prefix+"-"+role+".key")
	defer clear(key)
	pair, e := tls.X509KeyPair(c.read(fd, prefix+"-"+role+".crt"), key)
	if e != nil || pair.Leaf == nil || pair.Leaf.IsCA || time.Now().Before(pair.Leaf.NotBefore) || pair.Leaf.NotAfter.Before(c.expires) {
		return credential{}, invalid
	}
	ok := len(pair.Leaf.ExtKeyUsage) == 0
	for _, u := range pair.Leaf.ExtKeyUsage {
		ok = ok || u == usage || u == x509.ExtKeyUsageAny
	}
	if !ok {
		return credential{}, invalid
	}
	b, rest := pem.Decode(c.read(fd, prefix+"-"+ca+"-ca.crt"))
	if b == nil || b.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return credential{}, invalid
	}
	root, e := x509.ParseCertificate(b.Bytes)
	if e != nil || !root.IsCA || !root.BasicConstraintsValid || time.Now().Before(root.NotBefore) || root.NotAfter.Before(c.expires) {
		return credential{}, invalid
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return credential{roots, pair}, nil
}

func load(dir, state string) (*enrollment, error) {
	return loadEnrollment(dir, state, nil)
}

func loadEnrollment(dir, state string, next *nextRequest) (*enrollment, error) {
	fd, id, e := private(dir)
	if e != nil {
		return nil, invalid
	}
	defer unix.Close(fd)
	sd, sid, e := private(state)
	if e != nil {
		return nil, invalid
	}
	defer unix.Close(sd)
	if id.Ino == sid.Ino && id.Dev == sid.Dev {
		return nil, invalid
	}
	c := &enrollment{dir: dir, state: state, configID: id, stateID: sid, hashes: make(map[string][32]byte)}
	var d document
	if json.Unmarshal(c.read(fd, "witness.json"), &d, json.RejectUnknownMembers(true)) != nil {
		return nil, invalid
	}
	if next != nil {
		// Validate the consumed source exactly as on startup. Never return
		// its signer or allow this path to rearm its lease.
		old := *c
		old.consumed = true
		if old.bind(fd, sd, d) != nil || next.advance(&d) != nil {
			return nil, invalid
		}
		c.hashes = map[string][32]byte{"witness.json": old.hashes["witness.json"]}
		if c.bind(fd, sd, d) != nil || old.verify() != nil {
			return nil, invalid
		}
		// The serving process may hold the exclusive state lock. Reopen
		// without locking and verify both markers on the same journal.
		check, st, err := private(state)
		if err != nil {
			return nil, invalid
		}
		defer unix.Close(check)
		if st.Dev != sid.Dev || st.Ino != sid.Ino || old.guard(check, false) != nil || c.guard(check, false) != nil {
			return nil, invalid
		}
		next.result = d
		return c, nil
	}
	if c.bind(fd, sd, d) != nil {
		return nil, invalid
	}
	return c, nil
}

func (c *enrollment) bind(fd, sd int, d document) error {
	if !time.Now().Before(d.ExpiresAt) || len(d.DCSHosts) != 3 || len(d.Peers) < 1 || len(d.Peers) > 4 || d.Management.ServerName == "" || strings.ContainsAny(d.Management.ServerName, " \t\r\n\x00/:*") {
		return invalid
	}
	for _, resource := range []string{d.Target.Host, d.Target.Volume} {
		if len(resource) == 0 || len(resource) > 512 || strings.TrimSpace(resource) != resource || strings.ContainsAny(resource, "\x00\r\n") {
			return invalid
		}
	}
	c.expires = d.ExpiresAt
	seen := map[netip.Addr]bool{}
	for _, name := range []string{"dcs-a", "dcs-b", "dcs-c"} {
		a, err := netip.ParseAddr(d.DCSHosts[name])
		if err != nil || !a.Is4() || !a.IsPrivate() || seen[a] {
			return invalid
		}
		seen[a] = true
	}
	// A leader creation revision is unique in one etcd cluster. Changing
	// operator-supplied details such as timeline cannot reset this guard.
	t := d.Target.Previous
	term, err := json.Marshal(struct {
		Scope    string
		Cluster  uint64
		Revision int64
	}{t.Scope, t.Cluster, t.Revision})
	if err != nil {
		return invalid
	}
	digest := sha256.Sum256(term)
	c.marker = "signed-" + hex.EncodeToString(digest[:])
	raw := c.read(fd, "witness.key")
	defer clear(raw)
	seed, e := base64.StdEncoding.Strict().DecodeString(string(bytes.TrimSpace(raw)))
	defer clear(seed)
	if e != nil || len(seed) != ed25519.SeedSize || [32]byte(seed) == [32]byte{} {
		return invalid
	}
	signer := ed25519.NewKeyFromSeed(seed)
	defer clear(signer)
	if !signer.Public().(ed25519.PublicKey).Equal(d.Witness) {
		return invalid
	}
	dcs, e := c.tls(fd, "dcs", false)
	if e != nil {
		return invalid
	}
	api, e := c.tls(fd, "management", false)
	if e != nil {
		return invalid
	}
	c.managementClient = nodeidentity.Fingerprint(api.pair.Leaf.Raw)
	server, e := c.tls(fd, "fence", true)
	if e != nil {
		return invalid
	}
	provider, e := newManagement(d.Management, api)
	if e != nil {
		return invalid
	}
	pins := map[[32]byte]bool{sha256.Sum256(server.pair.Leaf.Raw): true}
	addresses := map[string]bool{d.Management.Address: true}
	for _, p := range d.Peers {
		addr, pin, err := p.validate()
		if err != nil || p.ServerName != "" || pins[pin] || addresses[p.Address] {
			return invalid
		}
		pins[pin], addresses[p.Address] = true, true
		c.peers = append(c.peers, hapgprimary.RemoteFencePeer{Address: addr, PeerSHA256: pin, Previous: d.Target.Previous, ExpiresAt: d.ExpiresAt, Identity: server.pair, Roots: server.roots})
	}
	observer := hapgprimary.EtcdVacancyObserver{Previous: d.Target.Previous, Member: d.DCSMember, Hosts: d.DCSHosts, Roots: dcs.roots, Client: dcs.pair}
	c.power, e = hapgprimary.NewPowerWitness(observer, d.Target, provider, signer, c.own)
	if e != nil || c.verify() != nil || c.guard(sd, false) != nil {
		return invalid
	}
	return nil
}

func (c *enrollment) verify() error {
	fd, st, e := private(c.dir)
	if e != nil {
		return invalid
	}
	defer unix.Close(fd)
	names, e := haagentfs.Names(fd, len(c.hashes))
	if e != nil || len(names) != len(c.hashes) || st.Dev != c.configID.Dev || st.Ino != c.configID.Ino || !time.Now().Before(c.expires) {
		return invalid
	}
	for name, sum := range c.hashes {
		raw, err := haagentfs.ReadFile(fd, name, 65536)
		ok := err == nil && sha256.Sum256(raw) == sum
		clear(raw)
		if !ok {
			return invalid
		}
	}
	return nil
}

// Persist before returning a signature. A fresh process cannot reconstruct
// uninterrupted fence history, so it must never rearm an already used term.
func (c *enrollment) guard(fd int, commit bool) error {
	raw, e := haagentfs.ReadFile(fd, c.marker, 64)
	if e != nil || c.consumed != (raw != nil) || c.consumed && string(raw) != "used\n" {
		return invalid
	}
	if commit && !c.consumed {
		if haagentfs.WriteNew(fd, c.marker, []byte("used\n")) != nil || unix.Fsync(fd) != nil {
			return invalid
		}
		c.consumed = true
	}
	return nil
}

// PowerWitness serializes all challenges, including the guard transition.
func (c *enrollment) own(ctx context.Context, fn func() error) error {
	if ctx.Err() != nil || c.verify() != nil {
		return invalid
	}
	if err := fn(); err != nil {
		return err
	}
	fd, st, e := private(c.state)
	if e != nil {
		return invalid
	}
	defer unix.Close(fd)
	if st.Dev != c.stateID.Dev || st.Ino != c.stateID.Ino || ctx.Err() != nil || c.verify() != nil {
		return invalid
	}
	return c.guard(fd, true)
}
