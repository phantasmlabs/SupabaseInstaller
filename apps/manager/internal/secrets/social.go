package secrets

import (
	"supabase-manager/internal/contracts"
	"time"
)

// Only for Manager's pinned, server-side Auth administration route.
func SocialAdminToken(keys contracts.ProjectSecrets, now time.Time) (string, error) {
	if !validHAServerKeys(keys, now) {
		return "", ErrHAServerSecrets
	}
	return signAPIKey(keys.JWTSecret, "service_role", now, now.Add(time.Minute))
}
