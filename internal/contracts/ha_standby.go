package contracts

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// HAStandby is a public receipt. Only a node RPC carries cloning credentials.
type HAStandby struct {
	ID             string    `json:"id"`
	ServerID       string    `json:"serverId"`
	PrimaryID      string    `json:"primaryId"`
	SeedID         string    `json:"seedId"`
	DCSID          string    `json:"dcsId"`
	WorkspaceID    string    `json:"workspaceId"`
	ManifestSHA256 string    `json:"manifestSha256"`
	SystemID       string    `json:"systemId"`
	Seat           string    `json:"seat"`
	NodeID         string    `json:"nodeId"`
	State          string    `json:"state"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}
type HAStandbyRequest struct {
	ID        string       `json:"id"`
	PrimaryID string       `json:"primaryId"`
	SeedID    string       `json:"seedId"`
	SystemID  string       `json:"systemId"`
	Action    string       `json:"action"`
	DCS       HADCSRequest `json:"dcs"`
	RootKey   []byte       `json:"rootKey,omitempty"`
	Password  string       `json:"password,omitempty"`
}

func (HAStandbyRequest) Format(w fmt.State, _ rune) {
	_, _ = w.Write([]byte("[redacted HA standby request]"))
}
func (HAStandbyRequest) LogValue() slog.Value {
	return slog.StringValue("[redacted HA standby request]")
}

// Preserve the upstream file representation exactly across the mTLS hop.
func ValidHARootKey(key []byte) bool {
	if len(key) != 64 {
		return false
	}
	for _, v := range key {
		if !(v >= '0' && v <= '9' || v >= 'a' && v <= 'f') {
			return false
		}
	}
	return true
}
func (r HAStandbyRequest) ValidAt(now time.Time) bool {
	d := r.DCS
	if !ValidPGSystemID(r.SystemID) || (d.Workspace.Seat == "A") != (r.Action == "export") || !d.ValidAt(now) {
		return false
	}
	seen := map[string]bool{}
	for _, id := range []string{r.ID, r.PrimaryID, r.SeedID, d.ID, d.Workspace.ID, d.Workspace.ServerID, d.Trust.ID} {
		if !haReservationID.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	if r.Action != "start" && (r.RootKey != nil || r.Password != "") {
		return false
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
	if r.Action == "export" || r.Action == "probe" {
		return r.Password == ""
	}
	if r.Action != "start" || !ValidHARootKey(r.RootKey) || len(r.Password) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(r.Password)
	defer clear(raw)
	return err == nil && len(raw) == 32
}
func DecodeHAStandbyRequest(raw []byte, now time.Time) (HAStandbyRequest, bool) {
	var r HAStandbyRequest
	if json.Unmarshal(raw, &r) != nil || !r.ValidAt(now) {
		clear(r.RootKey)
		return HAStandbyRequest{}, false
	}
	b, err := json.Marshal(r)
	defer clear(b)
	if err != nil || !bytes.Equal(raw, b) {
		clear(r.RootKey)
		return HAStandbyRequest{}, false
	}
	return r, true
}
