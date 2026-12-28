package contracts

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// BackupIdentityMigration proves agreement between Manager and the selected
// live generation. Neither signing keys nor database passwords cross the API.
type BackupIdentityMigration struct {
	ProjectID string           `json:"projectId"`
	Slug      string           `json:"slug"`
	Revision  int64            `json:"revision"`
	Proof     string           `json:"proof"`
	History   *IdentityHistory `json:"history,omitempty"`
}

func (m BackupIdentityMigration) Valid() bool {
	return ValidBackupID(m.ProjectID) && ValidBackupSlug(m.Slug) && m.Revision > 0 && sha256Pattern.MatchString(m.Proof)
}

// InstallerProof is deliberately not a migration authorization. It binds the
// live credential set, canonical configuration and user function environment
// without returning a usable enrollment request or the credentials to a host log.
func InstallerProof(id, slug string, revision int64, keys ProjectSecrets, cfg ProjectConfiguration, functions []byte) string {
	req := NewBackupIdentityMigration(id, slug, revision, keys)
	if !req.Valid() || cfg.Revision != revision || !cfg.Services.Database {
		return ""
	}
	proof := (IdentityHistory{Applied: "installer-inspection"}).Sign(req, cfg, functions, keys.JWTSecret)
	if proof == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("sbi/installer-check/v1\x00" + proof))
	return hex.EncodeToString(sum[:])
}

func NewBackupIdentityMigration(id, slug string, revision int64, s ProjectSecrets) BackupIdentityMigration {
	m := BackupIdentityMigration{ProjectID: id, Slug: slug, Revision: revision}
	if len(s.JWTSecret) < 32 || s.DatabasePassword == "" || s.AnonKey == "" || s.ServiceRoleKey == "" {
		return m
	}
	body, _ := json.Marshal([]any{m, s.DatabasePassword, s.AnonKey, s.ServiceRoleKey, s.SupabasePublishableKey, s.SupabaseSecretKey, s.AnonKeyAsymmetric, s.ServiceRoleKeyAsymmetric, s.JWTKeys, s.JWTJWKS})
	mac := hmac.New(sha256.New, []byte(s.JWTSecret))
	mac.Write([]byte("sbi/live-backup-identity/v1\x00"))
	mac.Write(body)
	m.Proof = hex.EncodeToString(mac.Sum(nil))
	return m
}

// RemoteProjectSlug is the Agent's private Compose and filesystem identity.
// The public slug is never used to select a local database on a remote node.
func RemoteProjectSlug(node, id, slug string) string {
	sum := sha256.Sum256([]byte("supabase-manager/v1\x00" + node + "\x00" + id + "\x00" + slug))
	return "remote-" + hex.EncodeToString(sum[:16])
}

// IdentityHistory authorizes only a metadata repair for an already bound
// database. The second MAC binds the original live proof to both ledgers,
// the full configuration and the exact rendered function environment.
type IdentityHistory struct {
	Applied          string `json:"applied"`
	Rotation         string `json:"rotation,omitempty"`
	RotationRevision int64  `json:"rotationRevision,omitempty"`
	Proof            string `json:"proof"`
}

func (h IdentityHistory) Sign(req BackupIdentityMigration, cfg ProjectConfiguration, functions []byte, secret string) string {
	if !ValidBackupID(h.Applied) || len(secret) < 32 || (h.Rotation == "" && h.RotationRevision != 0) ||
		(h.Rotation != "" && (!ValidBackupID(h.Rotation) || h.Rotation == h.Applied || h.RotationRevision < 2 || h.RotationRevision >= req.Revision)) {
		return ""
	}
	// Older projections use retain and empty interchangeably. Never mask
	// replacements, removals or inline secrets, or mutate the stored markers.
	raw, _ := json.Marshal(cfg)
	var normalized ProjectConfiguration
	if json.Unmarshal(raw, &normalized) != nil {
		return ""
	}
	marker := func(s *SecretInput) bool {
		if s.Value != "" || (s.Action != "" && s.Action != "retain") {
			return false
		}
		*s = SecretInput{}
		return true
	}
	if normalized.Auth.Captcha != nil && !marker(&normalized.Auth.Captcha.Secret) {
		return ""
	}
	if !marker(&normalized.General.StudioPassword) || !marker(&normalized.Auth.SMTP.Password) || !marker(&normalized.Auth.Phone.Secret) || !marker(&normalized.Storage.SecretAccessKey) {
		return ""
	}
	for name, v := range normalized.Auth.OAuth {
		if !marker(&v.Secret) {
			return ""
		}
		normalized.Auth.OAuth[name] = v
	}
	for i := range normalized.Functions.Variables {
		if !marker(&normalized.Functions.Variables[i].Value) {
			return ""
		}
	}
	normalized.Revision = req.Revision
	h.Proof = ""
	req.History = nil
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("sbi/identity-history/v1\x00"))
	if json.NewEncoder(mac).Encode([]any{req, h, normalized, sha256.Sum256(functions)}) != nil {
		return ""
	}
	return hex.EncodeToString(mac.Sum(nil))
}
