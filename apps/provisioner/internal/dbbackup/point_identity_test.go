package dbbackup

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestLocalPointIdentity(t *testing.T) {
	req := contracts.DatabaseBackupRequest{ProjectID: "bee", Slug: "bee", Revision: 1}
	for _, asymmetric := range []bool{false, true} {
		keys := fixtureSigningKeys(t, asymmetric)
		_, _, out := renderedFixture(t, req, keys)
		var check pointIdentity
		if err := check.prepare([]byte(out.Env)); err != nil || check.asymmetric != asymmetric {
			t.Fatalf("invalid rendered identity, asymmetric=%v", asymmetric)
		}
		digest := sha256.Sum256([]byte(check.nonce + ":" + keys.JWTSecret))
		lines := pointLines{catalog: &pointCatalog{identity: &check}}
		raw := "SBI_POINT|objects\nSBI_POINT|end\nSBI_JWT|" + hex.EncodeToString(digest[:]) + "\n"
		for _, v := range []byte(raw) {
			_, _ = lines.Write([]byte{v})
		}
		if lines.verified(nil) != nil || !check.matched {
			t.Fatal("failed to match the database")
		}
		_, _ = lines.Write([]byte("SBI_JWT|" + hex.EncodeToString(digest[:]) + "\n"))
		if lines.verified(nil) == nil {
			t.Fatal("accepted a repeated response")
		}
		var other pointIdentity
		if other.prepare([]byte(out.Env)) != nil || other.match(hex.EncodeToString(digest[:])) {
			t.Fatal("accepted evidence from another drill")
		}
		for _, invalid := range []string{
			strings.Replace(out.Env, keys.JWTSecret, "different", 1),
			strings.Replace(out.Env, keys.AnonKey, keys.ServiceRoleKey, 1),
			strings.Replace(out.Env, keys.ServiceRoleKey, "", 1),
			out.Env + "\nJWT_SECRET=" + keys.JWTSecret + "\n",
			strings.Replace(out.Env, "JWT_KEYS=", "JWT_KEYS=invalid", 1),
		} {
			var bad pointIdentity
			if err := bad.prepare([]byte(invalid)); !errors.Is(err, ErrVerification) {
				t.Fatal("accepted missing, mixed or duplicate identity material")
			}
		}
	}
}

func TestLocalPointIdentityRejectsMissingEvidence(t *testing.T) {
	f := newPointFixture(t)
	keys := fixtureSigningKeys(t, true)
	_, _, out := renderedFixture(t, f.req, keys)
	fixtureWrite(t, f.dir+"/.manager-runtime/current/.env", out.Env)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	// The ordinary test engine checks rows but never returns a JWT proof.
	if _, evidence, err := f.repo.VerifyPointIdentity(t.Context(), b.BackupID, ""); !errors.Is(err, ErrVerification) || evidence != (IdentityEvidence{}) {
		t.Fatal("reported identity without proof from the recovered database")
	}
}
