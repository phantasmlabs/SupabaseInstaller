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
	ProjectID string `json:"projectId"`
	Slug      string `json:"slug"`
	Revision  int64  `json:"revision"`
	Proof     string `json:"proof"`
}

func (m BackupIdentityMigration) Valid() bool {
	return ValidBackupID(m.ProjectID) && ValidBackupSlug(m.Slug) && m.Revision > 0 && sha256Pattern.MatchString(m.Proof)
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
