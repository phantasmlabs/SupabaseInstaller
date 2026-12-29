package hawitness

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"io"
	"time"

	"supabase-manager/internal/hapgprimary"
)

type managementBinding struct {
	Address      string                  `json:"address"`
	ClientSHA256 string                  `json:"clientSHA256"`
	Target       hapgprimary.PowerTarget `json:"target"`
	ExpiresAt    time.Time               `json:"expiresAt"`
}

// The local operator supplies the trusted controller key and hardware
// inventory independently of the signed handoff. Neither replaces the
// management endpoint, witness signing key or TLS trust.
type nextRequest struct {
	Management *managementBinding      `json:"management,omitempty"`
	Handoff    hapgprimary.WriterGrant `json:"handoff"`
	Plan       struct {
		GrantKey   ed25519.PublicKey `json:"grantKey"`
		Manifest   string            `json:"manifest"`
		Generation int64             `json:"generation"`
		Strict     *bool             `json:"strict"`
		Seat       string            `json:"seat"`
		Host       string            `json:"host"`
		Volume     string            `json:"volume"`
		Peers      []endpoint        `json:"peers"`
	} `json:"plan"`
	result document
}

func (r *nextRequest) advance(d *document) error {
	g, p := r.Handoff, r.Plan
	if len(p.GrantKey) != ed25519.PublicKeySize || [32]byte(p.GrantKey) == [32]byte{} || p.GrantKey.Equal(d.Witness) ||
		p.Strict == nil || *p.Strict != g.Strict || g.Generation != p.Generation || g.Manifest != p.Manifest ||
		g.Proof.Previous != d.Target.Previous || g.Proof.Current.Seat != p.Seat || g.IssuedAt.After(time.Now()) ||
		g.Verify(p.GrantKey, g.IssuedAt) != nil || p.Host == d.Target.Host || p.Volume == d.Target.Volume {
		return invalid
	}
	d.Target = hapgprimary.PowerTarget{Previous: g.Proof.Current, Host: p.Host, Volume: p.Volume}
	d.Peers = p.Peers
	return nil
}

// PrepareNextTerm verifies both enrollments offline. A historical signature
// proves continuity at issuance only. No journal writes or provider calls
// occur and the live witness keeps its lock until separately replaced.
func PrepareNextTerm(dir, state string, input io.Reader) ([]byte, error) {
	return nextDocument(dir, state, input, false)
}

// VerifyNextTerm additionally binds the offline proposal to the supplied
// management enrollment before the installer replaces the witness service.
func VerifyNextTerm(dir, state string, input io.Reader) ([]byte, error) {
	return nextDocument(dir, state, input, true)
}

func nextDocument(dir, state string, input io.Reader, activation bool) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(input, 65537))
	var r nextRequest
	if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &r, json.RejectUnknownMembers(true)) != nil {
		return nil, invalid
	}
	if activation != (r.Management != nil) {
		return nil, invalid
	}
	c, err := loadEnrollment(dir, state, &r)
	if err != nil {
		return nil, invalid
	}
	if m := r.Management; m != nil && (m.Address != r.result.Management.Address || m.Target != r.result.Target ||
		m.ClientSHA256 != c.managementClient || !m.ExpiresAt.After(time.Now())) {
		return nil, invalid
	}
	out, err := json.Marshal(r.result, json.Deterministic(true))
	if err != nil || len(out) > 65536 {
		return nil, invalid
	}
	return out, nil
}
