package dbbackup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"supabase-manager/apps/provisioner/internal/secrets"
	"supabase-manager/internal/authkeys"
	"supabase-manager/internal/contracts"
)

// IdentityEvidence intentionally omits token material, key IDs and digests.
// This only proves the identities in the archived runtime. It does not check
// an external OAuth provider or a live user's session.
type IdentityEvidence struct {
	LegacyRolesVerified bool   `json:"legacyRolesVerified"`
	DatabaseJWTMatched  bool   `json:"databaseJwtMatched"`
	AsymmetricBundle    string `json:"asymmetricBundle"`
}

type pointIdentity struct {
	nonce      string
	expected   [sha256.Size]byte
	asymmetric bool
	matched    bool
}

// VerifyPointIdentity can be used without extracting anything. When requested,
// publication of plaintext is conditional on the same authenticated drill.
func (r *Repository) VerifyPointIdentity(ctx context.Context, id, target string) (contracts.DatabaseBackup, IdentityEvidence, error) {
	var check pointIdentity
	b, err := r.drillPoint(ctx, id, target, &check)
	if err != nil {
		return contracts.DatabaseBackup{}, IdentityEvidence{}, err
	}
	evidence := IdentityEvidence{LegacyRolesVerified: true, DatabaseJWTMatched: true, AsymmetricBundle: "absent"}
	if check.asymmetric {
		evidence.AsymmetricBundle = "verified"
	}
	return b, evidence, nil
}

func (p *pointIdentity) prepare(raw []byte) error {
	var secret, anon, service string
	var bundle authkeys.Bundle
	keys := map[string]*string{
		"JWT_SECRET": &secret, "ANON_KEY": &anon, "SERVICE_ROLE_KEY": &service,
		"SUPABASE_PUBLISHABLE_KEY": &bundle.SupabasePublishableKey, "SUPABASE_SECRET_KEY": &bundle.SupabaseSecretKey,
		"ANON_KEY_ASYMMETRIC": &bundle.AnonKeyAsymmetric, "SERVICE_ROLE_KEY_ASYMMETRIC": &bundle.ServiceRoleKeyAsymmetric,
		"JWT_KEYS": &bundle.JWTKeys, "JWT_JWKS": &bundle.JWTJWKS,
	}
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, ok := strings.Cut(line, "=")
		ptr, selected := keys[strings.TrimSpace(name)]
		if !selected {
			continue
		}
		if !ok || ptr == nil || len(value) > 64<<10 {
			return ErrVerification
		}
		// Reverse render.escapeDotEnv for the selected keys only. Never
		// evaluate the archived file as a shell script or expand references.
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, `"`) {
			text, err := strconv.Unquote(value)
			if err != nil {
				return ErrVerification
			}
			value = strings.ReplaceAll(text, "$$", "$")
		}
		*ptr = value
		keys[strings.TrimSpace(name)] = nil
	}
	if len(secret) < 32 || !validLegacyRole(anon, secret, "anon") || !validLegacyRole(service, secret, "service_role") {
		return ErrVerification
	}
	if bundle != (authkeys.Bundle{}) {
		if bundle.Validate(secret) != nil {
			return ErrVerification
		}
		p.asymmetric = true
	}
	p.nonce = randomSuffix()
	p.expected = sha256.Sum256([]byte(p.nonce + ":" + secret))
	return nil
}

func validLegacyRole(token, secret, role string) bool {
	if secrets.VerifyAPIKey(token, secret, role) != nil {
		return false
	}
	part, _, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(part)
	var header struct{ Alg, Typ string }
	return err == nil && json.Unmarshal(raw, &header) == nil && header.Alg == "HS256" && header.Typ == "JWT"
}

func (p *pointIdentity) match(response string) bool {
	actual, err := hex.DecodeString(response)
	if err != nil || p.nonce == "" || p.matched || !hmac.Equal(actual, p.expected[:]) {
		return false
	}
	p.matched = true
	return true
}
