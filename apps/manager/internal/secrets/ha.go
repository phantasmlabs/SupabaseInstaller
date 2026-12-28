package secrets

import (
	"crypto/hmac"

	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

var (
	ErrHAServerSecrets = errors.New("HA server secrets unavailable")
	haServerID         = regexp.MustCompile("^[0-9a-f]{32}$")
)

// The store independently verifies the entire manifest against its allocation.
// Bind the ciphertext to the validated identity and a dedicated purpose, never
// to a reusable slug or to an individual node.
func haServerKind(s contracts.HAServer) (string, bool) {
	if s.State != "prepared" || !haServerID.MatchString(s.ID) || s.Generation != 1 ||
		len(s.ManifestSHA256) != 64 || !nodeidentity.ValidFingerprint(s.ManifestSHA256) {
		return "", false
	}
	return fmt.Sprintf("ha-server-project-secrets/v1/%d/%s", s.Generation, s.ManifestSHA256), true
}

// OpenHAServerEnvelope authenticates the existing envelope. Missing, corrupt
// and incomplete snapshots all fail closed without generating replacements.
func (c *Cipher) OpenHAServerEnvelope(s contracts.HAServer, e Envelope) (contracts.ProjectSecrets, error) {
	payload, err := c.openHAIdentity(s, e)
	return payload.ProjectSecrets, err
}

type haIdentity struct {
	contracts.ProjectSecrets
	Singleton string `json:"singletonPassword,omitempty"`
	Realtime  string `json:"realtimePassword,omitempty"`
}

func (c *Cipher) openHAIdentity(s contracts.HAServer, e Envelope) (haIdentity, error) {
	var empty haIdentity
	kind, ok := haServerKind(s)
	if !ok || c == nil || c.aead == nil || len(e.Ciphertext) > 4096 {
		return empty, ErrHAServerSecrets
	}
	raw, err := c.Decrypt(s.ID, kind, e)
	if err != nil {
		return empty, ErrHAServerSecrets
	}
	defer clear(raw)
	var keys haIdentity
	if json.Unmarshal(raw, &keys, json.RejectUnknownMembers(true)) != nil || !validHAServerKeys(keys.ProjectSecrets, time.Now()) {
		return empty, ErrHAServerSecrets
	}
	if keys.Singleton == "" && keys.Realtime == "" {
		derive := func(kind string) string {
			mac := hmac.New(sha256.New, []byte(keys.DatabasePassword))
			fmt.Fprintf(mac, "ha/workload/v1\x00%s\x00%s\x00%s", kind, s.ID, s.ManifestSHA256)
			return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		}
		keys.Singleton, keys.Realtime = derive("singleton"), derive("realtime")
	}
	if keys.Singleton == keys.Realtime {
		return empty, ErrHAServerSecrets
	}
	for _, v := range []string{keys.Singleton, keys.Realtime} {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(v)
		clear(raw)
		if err != nil || len(raw) != 32 || v == keys.DatabasePassword {
			return empty, ErrHAServerSecrets
		}
	}
	return keys, nil
}

func validHAServerKeys(k contracts.ProjectSecrets, now time.Time) bool {
	seen := make(map[string]bool)
	for _, field := range []struct {
		value string
		size  int
	}{
		{k.DatabasePassword, 32}, {k.JWTSecret, 32}, {k.DashboardPassword, 24}, {k.SecretKeyBase, 48},
		{k.RealtimeDBEncryptionKey, 12}, {k.LogflarePublicAccessToken, 32}, {k.LogflarePrivateAccessToken, 32},
		{k.S3ProtocolAccessKeyID, 16}, {k.S3ProtocolAccessKeySecret, 32}, {k.PoolerTenantID, 16},
	} {
		if len(field.value) != base64.RawURLEncoding.EncodedLen(field.size) || seen[field.value] {
			return false
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(field.value)
		clear(raw)
		if err != nil || len(raw) != field.size {
			return false
		}
		seen[field.value] = true
	}
	vault, err := hex.DecodeString(k.VaultEncryptionKey)
	defer clear(vault)
	return err == nil && len(vault) == 16 && hex.EncodeToString(vault) == k.VaultEncryptionKey &&
		validHAKey(k.AnonKey, k.JWTSecret, "anon", now) && validHAKey(k.ServiceRoleKey, k.JWTSecret, "service_role", now)
}

func validHAKey(token, secret, role string, now time.Time) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Issued  int64 `json:"iat"`
		Expires int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Issued <= 0 || claims.Issued > now.Unix() || claims.Expires <= now.Unix() {
		return false
	}
	// Reproduce this generator's exact HS256 header, issuer, role, lifetime
	// and signature. No claim supplied by the envelope selects the role.
	expected, err := generatedAPIKey(secret, role, time.Unix(claims.Issued, 0).UTC())
	return err == nil && hmac.Equal([]byte(token), []byte(expected))
}
