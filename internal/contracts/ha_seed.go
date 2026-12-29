package contracts

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"
)

type HASeed struct {
	ID             string    `json:"id"`
	ServerID       string    `json:"serverId"`
	DCSID          string    `json:"dcsId"`
	WorkspaceID    string    `json:"workspaceId"`
	ManifestSHA256 string    `json:"manifestSha256"`
	State          string    `json:"state"`
	SystemID       string    `json:"systemId"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// The fixed initialization RPC carries only the two values needed by the
// upstream entrypoint. Neither probe nor verification accepts credentials.
type HASeedRequest struct {
	ID         string       `json:"id"`
	Action     string       `json:"action"`
	DCS        HADCSRequest `json:"dcs"`
	RequireTLS bool         `json:"requireTls,omitempty"`
	Password   string       `json:"password,omitempty"`
	JWTSecret  string       `json:"jwtSecret,omitempty"`
}

func (HASeedRequest) Format(w fmt.State, _ rune) {
	_, _ = w.Write([]byte("[redacted HA seed request]"))
}
func (HASeedRequest) LogValue() slog.Value { return slog.StringValue("[redacted HA seed request]") }
func ValidPGSystemID(s string) bool {
	id, err := strconv.ParseUint(s, 10, 64)
	return err == nil && id != 0 && strconv.FormatUint(id, 10) == s
}
func (r HASeedRequest) ValidAt(now time.Time) bool {
	d := r.DCS
	if !haReservationID.MatchString(r.ID) || r.ID == d.ID || r.ID == d.Workspace.ID || r.ID == d.Trust.ID || r.ID == d.Workspace.ServerID || d.Action != "check" || d.Workspace.Seat != "A" || !d.ValidAt(now) {
		return false
	}
	if r.Action == "check" {
		return r.Password == "" && r.JWTSecret == ""
	}
	// The old Agent rejects this new field during the credential-free probe.
	if !r.RequireTLS || !d.Trust.ExpiresAt.After(now.Add(10*time.Minute)) {
		return false
	}
	if r.Action == "probe" {
		return r.Password == "" && r.JWTSecret == ""
	}
	if r.Action != "initialize" || r.Password == r.JWTSecret {
		return false
	}
	for _, v := range []string{r.Password, r.JWTSecret} {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(v)
		clear(raw)
		if err != nil || len(raw) != 32 || len(v) != 43 {
			return false
		}
	}
	return true
}
func DecodeHASeedRequest(raw []byte, now time.Time) (HASeedRequest, bool) {
	var r HASeedRequest
	if json.Unmarshal(raw, &r) != nil || !r.ValidAt(now) {
		return HASeedRequest{}, false
	}
	expected, err := json.Marshal(r)
	defer clear(expected)
	if err != nil || !bytes.Equal(raw, expected) {
		return HASeedRequest{}, false
	}
	return r, true
}
