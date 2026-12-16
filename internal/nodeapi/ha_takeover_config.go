package nodeapi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/nodeidentity"
)

// TakeoverConfig is a local, single-term enrollment. It must never be decoded
// from an RPC or emitted in diagnostics. The supervisor installs the lifecycle
// locks and alert sink before running the controller.
type TakeoverConfig struct {
	Controller *hapgprimary.DistributedTakeover `json:"-"`
	Replica    *hapgprimary.RemoteReplicaPeer   `json:"-"`
	DCS        hapgprimary.EtcdVacancyObserver  `json:"-"`
	DCSHosts   map[string]string                `json:"-"`
	Signer     ed25519.PrivateKey               `json:"-"`
	ExpiresAt  time.Time                        `json:"-"`

	replacement *replacementService
	dir         string
	identity    unix.Stat_t
	digests     map[string][32]byte
}

func (TakeoverConfig) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte("[redacted takeover configuration]"))
}
func (TakeoverConfig) LogValue() slog.Value {
	return slog.StringValue("[redacted takeover configuration]")
}

var errTakeoverConfig = errors.New("invalid or changed HA takeover enrollment")

type takeoverDocument struct {
	Replacement *replacementDocument   `json:"replacement,omitempty"`
	Role        string                 `json:"role"`
	NodeID      string                 `json:"nodeId"`
	Generation  int64                  `json:"generation"`
	Previous    hapgprimary.LeaderTerm `json:"previous"`
	ExpiresAt   time.Time              `json:"expiresAt"`
	DCSMember   string                 `json:"dcsMember"`
	DCSHosts    map[string]string      `json:"dcsHosts"`
	Witness     ed25519.PublicKey      `json:"witness"`
	Fence       takeoverEndpoint       `json:"fence"`
	Replica     *takeoverReplica       `json:"replica,omitempty"`
	Standbys    []takeoverStandby      `json:"standbys,omitempty"`
}
type takeoverReplica struct {
	Export           *replacementExport        `json:"export,omitempty"`
	AutoRejoin       bool                      `json:"autoRejoin,omitempty"`
	Request          contracts.HASwitchRequest `json:"request"`
	Address          string                    `json:"address"`
	ControllerSHA256 string                    `json:"controllerSHA256"`
}
type takeoverStandby struct {
	Request contracts.HASwitchRequest `json:"request"`
	Sample  takeoverEndpoint          `json:"sample"`
	Writer  takeoverEndpoint          `json:"writer"`
}
type takeoverEndpoint struct {
	Address    string `json:"address"`
	ServerName string `json:"serverName"`
	PeerSHA256 string `json:"peerSHA256"`
}

func privateTakeoverDir(fd int) (unix.Stat_t, bool) {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	return st, err == nil && st.Mode&07777 == 0700 && int(st.Uid) == os.Geteuid()
}

const takeoverLimit = 64 << 10

// Verify reopens the directory by path and validates its identity and each
// file. Never hot-reload a subset of a generation's keys or authorization.
func (c *TakeoverConfig) Verify() error {
	if c == nil || !time.Now().Before(c.ExpiresAt) {
		return errTakeoverConfig
	}
	fd, e := haagentfs.OpenRoot(c.dir)
	if e != nil {
		return errTakeoverConfig
	}
	defer unix.Close(fd)
	st, ok := privateTakeoverDir(fd)
	if !ok || c.identity.Dev != st.Dev || c.identity.Ino != st.Ino {
		return errTakeoverConfig
	}
	names, e := haagentfs.Names(fd, len(c.digests))
	if e != nil || len(names) != len(c.digests) {
		return errTakeoverConfig
	}
	for name, want := range c.digests {
		raw, e := haagentfs.ReadFile(fd, name, takeoverLimit)
		valid := e == nil && len(raw) > 0 && sha256.Sum256(raw) == want
		clear(raw)
		if !valid {
			return errTakeoverConfig
		}
	}
	return nil
}
func (c *TakeoverConfig) read(fd int, name string) []byte {
	b, e := haagentfs.ReadFile(fd, name, takeoverLimit)
	if e != nil || len(b) == 0 {
		return nil
	}
	c.digests[name] = sha256.Sum256(b)
	return b
}

type takeoverTLS struct {
	identity tls.Certificate
	roots    *x509.CertPool
}

func (c *TakeoverConfig) credentials(fd int, prefix string, server bool, now time.Time) (takeoverTLS, error) {
	var empty takeoverTLS
	role, ca, usage := "client", "server", x509.ExtKeyUsageClientAuth
	if server {
		role, ca, usage = "server", "client", x509.ExtKeyUsageServerAuth
	}
	cert := c.read(fd, prefix+"-"+role+".crt")
	key := c.read(fd, prefix+"-"+role+".key")
	defer clear(key)
	pair, e := tls.X509KeyPair(cert, key)
	if e != nil || pair.Leaf == nil || pair.Leaf.IsCA || now.Before(pair.Leaf.NotBefore) || pair.Leaf.NotAfter.Before(c.ExpiresAt) {
		return empty, errTakeoverConfig
	}
	allowed := len(pair.Leaf.ExtKeyUsage) == 0
	for _, v := range pair.Leaf.ExtKeyUsage {
		allowed = allowed || v == usage || v == x509.ExtKeyUsageAny
	}
	if !allowed {
		return empty, errTakeoverConfig
	}
	roots := x509.NewCertPool()
	raw := bytes.TrimSpace(c.read(fd, prefix+"-"+ca+"-ca.crt"))
	if len(raw) == 0 {
		return empty, errTakeoverConfig
	}
	for len(raw) > 0 {
		if !bytes.HasPrefix(raw, []byte("-----BEGIN CERTIFICATE-----")) {
			return empty, errTakeoverConfig
		}
		block, rest := pem.Decode(raw)
		if block == nil || block.Type != "CERTIFICATE" {
			return empty, errTakeoverConfig
		}
		root, e := x509.ParseCertificate(block.Bytes)
		if e != nil || !root.IsCA || !root.BasicConstraintsValid || now.Before(root.NotBefore) || root.NotAfter.Before(c.ExpiresAt) {
			return empty, errTakeoverConfig
		}
		roots.AddCert(root)
		raw = bytes.TrimSpace(rest)
	}
	return takeoverTLS{identity: pair, roots: roots}, nil
}

func (d takeoverDocument) peer(t takeoverTLS, e takeoverEndpoint, server bool) (hapgprimary.RemoteFencePeer, error) {
	var empty hapgprimary.RemoteFencePeer
	addr, err := netip.ParseAddrPort(e.Address)
	if err != nil || addr.String() != e.Address || !addr.Addr().Is4() || !(addr.Addr().IsPrivate() || addr.Addr().IsLoopback()) || addr.Port() < 1024 || addr.Port() == 5432 || !nodeidentity.ValidFingerprint(e.PeerSHA256) {
		return empty, errTakeoverConfig
	}
	if !server && (e.ServerName == "" || strings.ContainsAny(e.ServerName, " \t\r\n\x00/:*")) {
		return empty, errTakeoverConfig
	}
	raw, _ := hex.DecodeString(e.PeerSHA256)
	hash := [32]byte(raw)
	if hash == [32]byte{} || hash == sha256.Sum256(t.identity.Certificate[0]) {
		return empty, errTakeoverConfig
	}
	return hapgprimary.RemoteFencePeer{Address: addr, Previous: d.Previous, ServerName: e.ServerName, PeerSHA256: hash, Roots: t.roots, Identity: t.identity, ExpiresAt: d.ExpiresAt}, nil
}

func (d takeoverDocument) validRequest(q contracts.HASwitchRequest, now time.Time) bool {
	w := q.DCS.Workspace
	if q.Action != "inspect" || q.Leader != d.Previous.Seat || q.Target != q.Leader || q.SystemID != d.Previous.SystemID ||
		w.Scope != d.Previous.Scope || w.Seat == q.Leader || !q.ValidAt(now) || q.DCS.Trust.ExpiresAt.Before(d.ExpiresAt) ||
		w.Placements[q.Leader[0]-'A'].NodeID == d.NodeID {
		return false
	}
	port := w.Placements[w.Seat[0]-'A'].WriterPort
	return port >= 1024 && port != 5432
}

func (d takeoverDocument) valid(id string, generation int64, now time.Time) bool {
	if !nodeidentity.ValidName(id) || id == contracts.LocalNodeID || d.NodeID != id || d.Generation != generation || generation <= 0 || generation > 1<<53-1 ||
		d.Previous.ValidateHandoff(d.Previous, nil, false) != nil || !d.ExpiresAt.After(now) ||
		len(d.Witness) != ed25519.PublicKeySize || [32]byte(d.Witness) == [32]byte{} || len(d.DCSHosts) != 3 || d.DCSHosts[d.DCSMember] == "" {
		return false
	}
	seen := map[netip.Addr]bool{}
	for _, name := range []string{"dcs-a", "dcs-b", "dcs-c"} {
		a, e := netip.ParseAddr(d.DCSHosts[name])
		if e != nil || !a.Is4() || !a.IsPrivate() || seen[a] {
			return false
		}
		seen[a] = true
	}
	if d.Replacement != nil {
		q := d.Replacement.Request
		w := q.DCS.Workspace
		return d.Role == "replacement" && d.Replica == nil && d.Standbys == nil && len(d.Replacement.Sources) == 2 && q.ValidAt(now) && q.Action == "ready" && q.Leader == w.Seat && w.Seat == d.Previous.Seat && w.NodeID == id && w.Generation == generation && w.Scope == d.Previous.Scope && q.SystemID == d.Previous.SystemID && !q.DCS.Trust.ExpiresAt.Before(d.ExpiresAt)
	}
	if r := d.Replica; r != nil {
		w := r.Request.DCS.Workspace
		if w.NodeID != id || w.Generation != generation || !d.validRequest(r.Request, now) {
			return false
		}
	}
	if d.Role == "replica" {
		return d.Replica != nil && d.Standbys == nil
	}
	if d.Role != "controller" || len(d.Standbys) != 2 {
		return false
	}
	local := false
	for _, p := range d.Standbys {
		if !d.validRequest(p.Request, now) {
			return false
		}
		w := p.Request.DCS.Workspace
		if w.NodeID == id {
			if w.Generation != generation {
				return false
			}
			if d.Replica != nil {
				if !reflect.DeepEqual(p.Request, d.Replica.Request) || p.Sample.Address != d.Replica.Address {
					return false
				}
				local = true
			}
		}
	}
	a, b := d.Standbys[0].Request, d.Standbys[1].Request
	x, y := a.DCS.Workspace, b.DCS.Workspace
	return (d.Replica == nil || local) && x.Seat != y.Seat && x.NodeID != y.NodeID &&
		x.ManifestSHA256 == y.ManifestSHA256 && x.Generation == y.Generation && x.Replication == y.Replication && x.Placements == y.Placements &&
		x.MaxConnections == y.MaxConnections && x.ID == y.ID && a.DCS.Trust.ID == b.DCS.Trust.ID && a.DCS.ID == b.DCS.ID && a.PrimaryID == b.PrimaryID && a.SeedID == b.SeedID
}

// LoadTakeoverConfig loads only fixed filenames from a private local bundle.
// The operator supplies the prior authenticated term, never a remote peer.
func LoadTakeoverConfig(dir, id string, generation int64) (*TakeoverConfig, error) {
	fd, e := haagentfs.OpenRoot(dir)
	if e != nil {
		return nil, errTakeoverConfig
	}
	defer unix.Close(fd)
	st, ok := privateTakeoverDir(fd)
	if !ok {
		return nil, errTakeoverConfig
	}
	c := &TakeoverConfig{dir: dir, identity: st, digests: make(map[string][32]byte)}
	var d takeoverDocument
	now := time.Now()
	if json.Unmarshal(c.read(fd, "takeover.json"), &d, json.RejectUnknownMembers(true)) != nil || !d.valid(id, generation, now) {
		return nil, errTakeoverConfig
	}
	c.ExpiresAt, c.DCSHosts = d.ExpiresAt, d.DCSHosts
	dcs, e := c.credentials(fd, "dcs", false, now)
	if e != nil {
		return nil, e
	}
	c.DCS = hapgprimary.EtcdVacancyObserver{Previous: d.Previous, Member: d.DCSMember, Hosts: c.DCSHosts, Roots: dcs.roots, Client: dcs.identity}
	fenceTLS, e := c.credentials(fd, "fence", false, now)
	if e != nil {
		return nil, e
	}
	fence, e := d.peer(fenceTLS, d.Fence, false)
	if e != nil {
		return nil, e
	}
	probe, e := fence.Probe(d.Witness)
	if e != nil {
		return nil, errTakeoverConfig
	}
	if d.Replacement != nil {
		if e := c.replacementConfig(fd, d, probe, now); e != nil {
			return nil, e
		}
	}
	if r := d.Replica; r != nil {
		server, e := c.credentials(fd, "sample", true, now)
		if e != nil {
			return nil, e
		}
		endpoint, e := d.peer(server, takeoverEndpoint{Address: r.Address, PeerSHA256: r.ControllerSHA256}, true)
		if e != nil || endpoint.Address == fence.Address || int(endpoint.Address.Port()) == r.Request.DCS.Workspace.Placements[r.Request.DCS.Workspace.Seat[0]-'A'].WriterPort {
			return nil, errTakeoverConfig
		}
		c.Replica = &hapgprimary.RemoteReplicaPeer{Request: r.Request, TLS: endpoint, Witness: d.Witness, Fence: probe}
		if x := r.Export; x != nil {
			cred, e := c.credentials(fd, "rejoin", true, now)
			if e != nil || !r.AutoRejoin {
				return nil, errTakeoverConfig
			}
			ep, e := d.peer(cred, takeoverEndpoint{Address: x.Address, PeerSHA256: x.ClientSHA256}, true)
			w := r.Request.DCS.Workspace
			export := &hapgprimary.RejoinTransfer{TLS: ep, Manifest: w.ManifestSHA256, MaxBytes: x.MaxBytes, Strict: w.Replication == "strict_sync"}
			if e != nil || ep.Address == endpoint.Address || ep.Address == fence.Address || int(ep.Address.Port()) == w.Placements[w.Seat[0]-'A'].WriterPort || export.Validate(true) != nil {
				return nil, errTakeoverConfig
			}
			c.Replica.Export = export
		}
		if r.AutoRejoin {
			c.Replica.OnRejoin = func(result hapgprimary.LocalRejoin, err error) {
				if err != nil {
					slog.Error("HA replacement staging failed; keep old writer isolated", "volume", result.Standby.Volume)
					return
				}
				slog.Info("HA replacement staged offline", "volume", result.Standby.Volume, "replay", result.Replay)
			}
		}
		c.DCS.StrictSync = r.Request.DCS.Workspace.Replication == "strict_sync"
	}
	if d.Role == "controller" {
		if e := c.controller(fd, d, fence, now); e != nil {
			clear(c.Signer)
			return nil, e
		}
	}
	if e := c.Verify(); e != nil {
		c.replacement.clear()
		clear(c.Signer)
		return nil, e
	}
	return c, nil
}

func (c *TakeoverConfig) controller(fd int, d takeoverDocument, fence hapgprimary.RemoteFencePeer, now time.Time) error {
	sample, e := c.credentials(fd, "sample", false, now)
	if e != nil {
		return e
	}
	grant, e := c.credentials(fd, "grant", false, now)
	if e != nil {
		return e
	}
	raw := c.read(fd, "grant-signer.key")
	defer clear(raw)
	input := bytes.TrimSpace(raw)
	if len(input) != base64.StdEncoding.EncodedLen(ed25519.SeedSize) {
		return errTakeoverConfig
	}
	seed := make([]byte, base64.StdEncoding.DecodedLen(len(input)))
	defer clear(seed)
	n, e := base64.StdEncoding.Strict().Decode(seed, input)
	if e != nil || n != ed25519.SeedSize || [ed25519.SeedSize]byte(seed) == [ed25519.SeedSize]byte{} {
		return errTakeoverConfig
	}
	c.Signer = ed25519.NewKeyFromSeed(seed[:n])
	pub := c.Signer.Public().(ed25519.PublicKey)
	if pub.Equal(d.Witness) {
		return errTakeoverConfig
	}
	c.DCS.StrictSync = d.Standbys[0].Request.DCS.Workspace.Replication == "strict_sync"
	plan := &hapgprimary.DistributedTakeover{DCS: c.DCS, Fence: fence, Witness: d.Witness}
	addresses := map[netip.AddrPort]bool{fence.Address: true}
	certs := map[[32]byte]bool{fence.PeerSHA256: true}
	for i, member := range d.Standbys {
		w := member.Request.DCS.Workspace
		s, e := d.peer(sample, member.Sample, false)
		if e != nil {
			return e
		}
		g, e := d.peer(grant, member.Writer, false)
		if e != nil {
			return e
		}
		for _, p := range []hapgprimary.RemoteFencePeer{s, g} {
			if addresses[p.Address] || certs[p.PeerSHA256] {
				return errTakeoverConfig
			}
			addresses[p.Address], certs[p.PeerSHA256] = true, true
		}
		if c.Replica != nil && w.NodeID == d.NodeID {
			local := c.Replica.TLS
			if sha256.Sum256(local.Identity.Certificate[0]) != s.PeerSHA256 ||
				sha256.Sum256(s.Identity.Certificate[0]) != local.PeerSHA256 ||
				!verifyTakeoverPair(local.Identity, s.Roots, s.ServerName, x509.ExtKeyUsageServerAuth, now) ||
				!verifyTakeoverPair(s.Identity, local.Roots, "", x509.ExtKeyUsageClientAuth, now) {
				return errTakeoverConfig
			}
		}
		plan.Standbys[i] = hapgprimary.RemoteReplicaPeer{TLS: s, Request: member.Request}
		plan.Writers[i] = hapgprimary.WriterGrantPeer{TLS: g, Seat: w.Seat, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: c.DCS.StrictSync, Key: pub}
	}
	if _, e := hapgprimary.NewRemoteWriterIssuer(c.Signer, plan.Writers[0], plan.Writers[1]); e != nil {
		return errTakeoverConfig
	}
	c.Controller = plan
	return nil
}

// A combined Agent can preflight both ends of the local mTLS hop offline.
func verifyTakeoverPair(identity tls.Certificate, roots *x509.CertPool, name string, purpose x509.ExtKeyUsage, now time.Time) bool {
	intermediates := x509.NewCertPool()
	for _, der := range identity.Certificate[1:] {
		ca, e := x509.ParseCertificate(der)
		if e != nil {
			return false
		}
		intermediates.AddCert(ca)
	}
	_, e := identity.Leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: name, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{purpose}})
	return e == nil
}
