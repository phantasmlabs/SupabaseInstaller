package contracts

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// HAPrimary identifies one run of the original offline database, not a
// permanent assignment of the writer role or evidence of replication.
type HAPrimary struct {
	ID             string    `json:"id"`
	ServerID       string    `json:"serverId"`
	SeedID         string    `json:"seedId"`
	DCSID          string    `json:"dcsId"`
	WorkspaceID    string    `json:"workspaceId"`
	ManifestSHA256 string    `json:"manifestSha256"`
	SystemID       string    `json:"systemId"`
	State          string    `json:"state"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}
type HAPrimaryRequest struct {
	ID       string       `json:"id"`
	SeedID   string       `json:"seedId"`
	SystemID string       `json:"systemId"`
	Action   string       `json:"action"`
	DCS      HADCSRequest `json:"dcs"`
	Password string       `json:"password,omitempty"`
}

func (HAPrimaryRequest) Format(w fmt.State, _ rune) {
	_, _ = w.Write([]byte("[redacted HA primary request]"))
}
func (HAPrimaryRequest) LogValue() slog.Value {
	return slog.StringValue("[redacted HA primary request]")
}
func (r HAPrimaryRequest) ValidAt(now time.Time) bool {
	d := r.DCS
	if !ValidPGSystemID(r.SystemID) || d.Workspace.Seat != "A" || !d.ValidAt(now) {
		return false
	}
	seen := map[string]bool{}
	for _, id := range []string{r.ID, r.SeedID, d.ID, d.Workspace.ID, d.Workspace.ServerID, d.Trust.ID} {
		if !haReservationID.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	if r.Action == "stop" {
		return d.Action == "stop" && r.Password == ""
	}
	if d.Action != "check" {
		return false
	}
	if r.Action == "check" {
		return r.Password == ""
	}
	if !d.Trust.ExpiresAt.After(now.Add(10 * time.Minute)) {
		return false
	}
	if r.Action == "probe" {
		return r.Password == ""
	}
	if r.Action != "start" || len(r.Password) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(r.Password)
	defer clear(raw)
	return err == nil && len(raw) == 32
}
func DecodeHAPrimaryRequest(raw []byte, now time.Time) (HAPrimaryRequest, bool) {
	var r HAPrimaryRequest
	if json.Unmarshal(raw, &r) != nil || !r.ValidAt(now) {
		return HAPrimaryRequest{}, false
	}
	b, err := json.Marshal(r)
	defer clear(b)
	if err != nil || !bytes.Equal(raw, b) {
		return HAPrimaryRequest{}, false
	}
	return r, true
}
