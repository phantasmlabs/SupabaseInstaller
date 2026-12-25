// Package dbidentity binds a Manager signing key to a physical PostgreSQL cluster.
package dbidentity

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// Binding is safe to persist in PostgreSQL. It cannot be used to sign tokens.
func Binding(secret, projectID, slug, systemID string) string {
	id, err := strconv.ParseUint(systemID, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != systemID || len(secret) < 32 || projectID == "" || slug == "" || strings.ContainsAny(projectID+slug, "\x00") {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("sbi/backup-jwt/v1\x00" + projectID + "\x00" + slug + "\x00" + systemID))
	return hex.EncodeToString(mac.Sum(nil))
}
