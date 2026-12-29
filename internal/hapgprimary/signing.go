package hapgprimary

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"path/filepath"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgseed"
)

//go:embed signing.py
var signingBody string

// VerifySigningIdentity is called under the DCS, database and application
// claims. Neither the Manager signing key nor its proof belongs in argv.
func (r Runner) VerifySigningIdentity(ctx context.Context, q contracts.HAAppRequest) error {
	if q.Action != "start" || !q.ValidAt(time.Now()) || !digest.MatchString(r.Image) || !filepath.IsAbs(r.Root) || filepath.Clean(r.Root) != r.Root || r.Root == "/" {
		return unavailable
	}
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	if q.DCS.Workspace.Seat != "A" {
		m.asStandby(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	}
	id, err := m.runningID(ctx, docker)
	if err != nil {
		return unavailable
	}
	proof := hapgseed.SigningProof(contracts.HASeedRequest{ID: q.SeedID, DCS: q.DCS, JWTSecret: q.JWTSecret})
	var salt [16]byte
	rand.Read(salt[:])
	nonce := fmt.Sprintf("%x", salt)
	input := fmt.Appendf(nil, "%x\n%s\n%x\n", sha256.Sum256([]byte(proof+":"+q.SystemID)), nonce, sha256.Sum256([]byte(nonce+":"+q.JWTSecret)))
	defer clear(input)
	out, err := docker(ctx, input, "container", "exec", "-i", id, "python3", "-c", restScript+"\n"+signingBody, q.SystemID, m.alias)
	if err != nil || string(out) != "verified\n" {
		return unavailable
	}
	return nil
}
