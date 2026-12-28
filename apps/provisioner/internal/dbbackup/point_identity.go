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

	"supabase-manager/apps/provisioner/internal/dbidentity"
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
	expectedAssets    string
	nonce             string
	expected, binding [sha256.Size]byte
	requireBinding    bool
	asymmetric        bool
	matched           bool
}

// VerifyPointIdentity can be used without extracting anything. When requested,
// publication of plaintext is conditional on the same authenticated drill.
func (r *Repository) VerifyPointIdentity(ctx context.Context, id, target string) (contracts.DatabaseBackup, IdentityEvidence, error) {
	return r.verifyIdentifiedPoint(ctx, id, target, "")
}

// VerifyInstallerPoint never accepts an older unbound point, even if its
// legacy tokens are internally consistent. Do not change ordinary restore.
func (r *Repository) VerifyInstallerPoint(ctx context.Context, id, assets string) (contracts.DatabaseBackup, IdentityEvidence, error) {
	if !dockerID.MatchString(assets) {
		return contracts.DatabaseBackup{}, IdentityEvidence{}, ErrVerification
	}
	return r.verifyIdentifiedPoint(ctx, id, "", assets)
}

func (r *Repository) verifyIdentifiedPoint(ctx context.Context, id, target, assets string) (contracts.DatabaseBackup, IdentityEvidence, error) {
	check := pointIdentity{expectedAssets: assets}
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

func (p *pointIdentity) prepare(raw []byte, b contracts.DatabaseBackup, enrolled string) error {
	keys, err := verifiedRuntimeKeys(raw, false)
	if err != nil {
		return err
	}
	secret := keys.JWTSecret
	p.asymmetric = keys.JWTKeys != ""
	binding := dbidentity.Binding(secret, b.ProjectID, b.Slug, b.SystemID)
	if binding == "" || enrolled != "" && enrolled != b.SystemID {
		return ErrVerification
	}
	p.requireBinding = enrolled != ""
	p.nonce = randomSuffix()
	p.binding = sha256.Sum256([]byte(p.nonce + ":" + binding))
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
	legacy, binding, ok := strings.Cut(response, "|")
	// Only SQL NULL denotes absence. Every present value must match.
	if !ok || p.nonce == "" || p.matched || binding == "-" && (p.requireBinding || legacy == "-") {
		return false
	}
	matches := func(value string, want [sha256.Size]byte) bool {
		if value == "-" {
			return true
		}
		actual, err := hex.DecodeString(value)
		return err == nil && hmac.Equal(actual, want[:])
	}
	if !matches(legacy, p.expected) || !matches(binding, p.binding) {
		return false
	}
	p.matched = true
	return true
}

func verifiedRuntimeKeys(raw []byte, live bool) (contracts.ProjectSecrets, error) {
	var out contracts.ProjectSecrets
	var bundle authkeys.Bundle
	keys := map[string]*string{
		"JWT_SECRET": &out.JWTSecret, "ANON_KEY": &out.AnonKey, "SERVICE_ROLE_KEY": &out.ServiceRoleKey,
		"SUPABASE_PUBLISHABLE_KEY": &bundle.SupabasePublishableKey, "SUPABASE_SECRET_KEY": &bundle.SupabaseSecretKey,
		"ANON_KEY_ASYMMETRIC": &bundle.AnonKeyAsymmetric, "SERVICE_ROLE_KEY_ASYMMETRIC": &bundle.ServiceRoleKeyAsymmetric,
		"JWT_KEYS": &bundle.JWTKeys, "JWT_JWKS": &bundle.JWTJWKS,
	}
	if live {
		keys["POSTGRES_PASSWORD"] = &out.DatabasePassword
	}
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, ok := strings.Cut(line, "=")
		ptr, selected := keys[strings.TrimSpace(name)]
		if !selected {
			continue
		}
		if !ok || ptr == nil || len(value) > 64<<10 {
			return contracts.ProjectSecrets{}, ErrVerification
		}
		// Reverse dotenv.Render for the selected keys only. Never
		// evaluate the archived file as a shell script or expand references.
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, `"`) {
			text, err := strconv.Unquote(value)
			if err != nil {
				return contracts.ProjectSecrets{}, ErrVerification
			}
			value = strings.ReplaceAll(text, "$$", "$")
		}
		*ptr = value
		keys[strings.TrimSpace(name)] = nil
	}
	if len(out.JWTSecret) < 32 || !validLegacyRole(out.AnonKey, out.JWTSecret, "anon") || !validLegacyRole(out.ServiceRoleKey, out.JWTSecret, "service_role") {
		return contracts.ProjectSecrets{}, ErrVerification
	}
	if bundle != (authkeys.Bundle{}) {
		if bundle.Validate(out.JWTSecret) != nil {
			return contracts.ProjectSecrets{}, ErrVerification
		}
		out.SupabasePublishableKey, out.SupabaseSecretKey = bundle.SupabasePublishableKey, bundle.SupabaseSecretKey
		out.AnonKeyAsymmetric, out.ServiceRoleKeyAsymmetric = bundle.AnonKeyAsymmetric, bundle.ServiceRoleKeyAsymmetric
		out.JWTKeys, out.JWTJWKS = bundle.JWTKeys, bundle.JWTJWKS
	}
	return out, nil
}
