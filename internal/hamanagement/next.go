package hamanagement

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"io"
	"net/netip"
	"slices"
	"strings"
	"time"

	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/nodeidentity"
)

type nextEndpoint struct {
	Address    string `json:"address"`
	ServerName string `json:"serverName,omitempty"`
	PeerSHA256 string `json:"peerSHA256"`
}

// The local plan supplies the trusted signer and physical inventory separately
// from the grant. A witness proposal alone cannot select a management target.
type nextRequest struct {
	Handoff hapgprimary.WriterGrant `json:"handoff"`
	Plan    struct {
		GrantKey   ed25519.PublicKey `json:"grantKey"`
		Manifest   string            `json:"manifest"`
		Generation int64             `json:"generation"`
		Strict     *bool             `json:"strict"`
		Seat       string            `json:"seat"`
		Host       string            `json:"host"`
		Volume     string            `json:"volume"`
		Peers      []nextEndpoint    `json:"peers"`
	} `json:"plan"`
	Witness struct {
		Target     hapgprimary.PowerTarget `json:"target"`
		ExpiresAt  time.Time               `json:"expiresAt"`
		DCSMember  string                  `json:"dcsMember"`
		DCSHosts   map[string]string       `json:"dcsHosts"`
		Management nextEndpoint            `json:"management"`
		Peers      []nextEndpoint          `json:"peers"`
		Witness    ed25519.PublicKey       `json:"witness"`
	} `json:"witness"`
}

func (r *nextRequest) matches(c *enrollment) bool {
	g, p, w := r.Handoff, r.Plan, r.Witness
	now := time.Now()
	if len(p.GrantKey) != ed25519.PublicKeySize || [32]byte(p.GrantKey) == [32]byte{} ||
		len(w.Witness) != ed25519.PublicKeySize || [32]byte(w.Witness) == [32]byte{} || p.GrantKey.Equal(w.Witness) ||
		g.Proof.Previous != c.Target.Previous || g.Proof.Current.Seat != p.Seat || g.IssuedAt.After(now) ||
		p.Strict == nil || *p.Strict != g.Strict || p.Manifest != g.Manifest || p.Generation != g.Generation ||
		g.Verify(p.GrantKey, g.IssuedAt) != nil || !resource(p.Host) || !resource(p.Volume) ||
		p.Host == c.Target.Host || p.Volume == c.Target.Volume ||
		w.Target != (hapgprimary.PowerTarget{Host: p.Host, Volume: p.Volume, Previous: g.Proof.Current}) {
		return false
	}
	leaf := c.tls.Certificates[0].Leaf
	m := w.Management
	if !now.Before(w.ExpiresAt) || m.Address != c.Address || m.PeerSHA256 != nodeidentity.Fingerprint(leaf.Raw) ||
		m.ServerName == "" || strings.ContainsAny(m.ServerName, " \t\r\n\x00/:*") || leaf.VerifyHostname(m.ServerName) != nil ||
		len(w.DCSHosts) != 3 || w.DCSHosts[w.DCSMember] == "" || len(p.Peers) < 1 || len(p.Peers) > 4 || !slices.Equal(w.Peers, p.Peers) {
		return false
	}
	hosts := map[netip.Addr]bool{}
	for _, name := range []string{"dcs-a", "dcs-b", "dcs-c"} {
		a, err := netip.ParseAddr(w.DCSHosts[name])
		if err != nil || !a.Is4() || !a.IsPrivate() || hosts[a] {
			return false
		}
		hosts[a] = true
	}
	addresses := map[string]bool{m.Address: true}
	pins := map[string]bool{}
	for _, peer := range p.Peers {
		a, err := netip.ParseAddrPort(peer.Address)
		if err != nil || a.String() != peer.Address || !a.Addr().Is4() || !(a.Addr().IsPrivate() || a.Addr().IsLoopback()) ||
			a.Port() < 1024 || a.Port() == 5432 || peer.ServerName != "" || !nodeidentity.ValidFingerprint(peer.PeerSHA256) ||
			peer.PeerSHA256 == strings.Repeat("0", 64) || addresses[peer.Address] || pins[peer.PeerSHA256] {
			return false
		}
		addresses[peer.Address], pins[peer.PeerSHA256] = true, true
	}
	return true
}

// PrepareNextTerm derives only a target change. An expired grant is history,
// never an authorization to query devices or replace the running service.
func PrepareNextTerm(dir string, input io.Reader) ([]byte, error) {
	const limit = 128 << 10
	raw, err := io.ReadAll(io.LimitReader(input, limit+1))
	var request nextRequest
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &request, json.RejectUnknownMembers(true)) != nil {
		return nil, invalid
	}
	c, err := credentials(dir)
	if err != nil || !request.matches(c) || c.verify() != nil {
		return nil, invalid
	}
	next := c.document
	next.Target = request.Witness.Target
	return json.Marshal(next)
}
