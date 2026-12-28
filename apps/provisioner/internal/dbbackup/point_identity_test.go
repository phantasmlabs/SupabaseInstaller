package dbbackup

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/dbidentity"
	"supabase-manager/internal/contracts"
)

func TestLocalPointIdentity(t *testing.T) {
	req := contracts.DatabaseBackupRequest{ProjectID: "bee", Slug: "bee", Revision: 1}
	b := contracts.DatabaseBackup{DatabaseBackupRequest: req, SystemID: "123"}
	for _, asymmetric := range []bool{false, true} {
		keys := fixtureSigningKeys(t, asymmetric)
		_, _, out := renderedFixture(t, req, keys)
		var check pointIdentity
		if err := check.prepare([]byte(out.Env), b, ""); err != nil || check.asymmetric != asymmetric {
			t.Fatalf("invalid rendered identity, asymmetric=%v", asymmetric)
		}
		digest := sha256.Sum256([]byte(check.nonce + ":" + keys.JWTSecret))
		lines := pointLines{catalog: &pointCatalog{identity: &check}}
		raw := "SBI_POINT|objects\nSBI_POINT|end\nSBI_JWT|" + hex.EncodeToString(digest[:]) + "|-" + "\n"
		for _, v := range []byte(raw) {
			_, _ = lines.Write([]byte{v})
		}
		if lines.verified(nil) != nil || !check.matched {
			t.Fatal("failed to match the database")
		}
		_, _ = lines.Write([]byte("SBI_JWT|" + hex.EncodeToString(digest[:]) + "|-" + "\n"))
		if lines.verified(nil) == nil {
			t.Fatal("accepted a repeated response")
		}
		var other pointIdentity
		if other.prepare([]byte(out.Env), b, "") != nil || other.match(hex.EncodeToString(digest[:])+"|-") {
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
			if err := bad.prepare([]byte(invalid), b, ""); !errors.Is(err, ErrVerification) {
				t.Fatal("accepted missing, mixed or duplicate identity material")
			}
		}
	}
}

func TestLocalPointIdentityRejectsMissingEvidence(t *testing.T) {
	f := newPointFixture(t)
	keys := fixtureSigningKeys(t, true)
	f.engine.jwt = keys.JWTSecret
	_, _, out := renderedFixture(t, f.req, keys)
	fixtureWrite(t, f.dir+"/.manager-runtime/current/.env", out.Env)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	f.engine.jwt = "" // Simulate a verifier with no database evidence.
	if _, evidence, err := f.repo.VerifyPointIdentity(t.Context(), b.BackupID, ""); !errors.Is(err, ErrVerification) || evidence != (IdentityEvidence{}) {
		t.Fatal("reported identity without proof from the recovered database")
	}
}

func TestDatabaseProofRequiresAllAvailableEvidence(t *testing.T) {
	req := contracts.DatabaseBackupRequest{ProjectID: "bee", Slug: "bee", Revision: 1}
	b := contracts.DatabaseBackup{DatabaseBackupRequest: req, SystemID: "123"}
	keys := fixtureSigningKeys(t, true)
	_, _, out := renderedFixture(t, req, keys)
	var proof pointIdentity
	if err := proof.prepare([]byte(out.Env), b, "123"); err != nil {
		t.Fatal(err)
	}
	digest := func(value string) string {
		sum := sha256.Sum256([]byte(proof.nonce + ":" + value))
		return hex.EncodeToString(sum[:])
	}
	legacy := digest(keys.JWTSecret)
	binding := func(project, slug, system string) string {
		return digest(dbidentity.Binding(keys.JWTSecret, project, slug, system))
	}
	bound := binding("bee", "bee", "123")
	for _, response := range []string{"-|" + bound, legacy + "|" + bound} {
		check := proof
		if !check.match(response) || check.match(response) {
			t.Fatal("expected one successful response")
		}
	}
	for _, response := range []string{"-|-", legacy + "|-", digest("") + "|" + bound, legacy + "|" + digest(""), "-|" + binding("other", "bee", "123"), "-|" + binding("bee", "other", "123"), "-|" + binding("bee", "bee", "456"), legacy + "|" + bound + "|extra", legacy + "|bad"} {
		check := proof
		if check.match(response) {
			t.Fatal("accepted absent, conflicting or malformed evidence")
		}
	}
	var wrong pointIdentity
	if wrong.prepare([]byte(out.Env), b, "456") == nil {
		t.Fatal("accepted another cluster")
	}
	proof.requireBinding = false
	if proof.match("-|-") || proof.match(digest("wrong")+"|"+bound) || proof.match(legacy+"|"+digest("wrong")) {
		t.Fatal("legacy fallback bypass")
	}
}
