package contracts

import (
	"bytes"
	"encoding/json"
	"time"
)

type HADCS struct {
	ID             string         `json:"id"`
	ServerID       string         `json:"serverId"`
	WorkspaceID    string         `json:"workspaceId"`
	TrustID        string         `json:"trustId"`
	ManifestSHA256 string         `json:"manifestSha256"`
	State          string         `json:"state"`
	CreatedAt      time.Time      `json:"createdAt"`
	UpdatedAt      time.Time      `json:"updatedAt"`
	Members        [3]HADCSMember `json:"members"`
}
type HADCSMember struct {
	Seat   string `json:"seat"`
	NodeID string `json:"nodeId"`
	State  string `json:"state"`
}
type HADCSRequest struct {
	ID        string             `json:"id"`
	Action    string             `json:"action"`
	Workspace HAWorkspaceRequest `json:"workspace"`
	Trust     HATrustRequest     `json:"trust"`
}

func (r HADCSRequest) ValidAt(now time.Time) bool {
	w, t := r.Workspace, r.Trust
	if !haReservationID.MatchString(r.ID) || r.ID == w.ID || r.ID == t.ID || r.ID == w.ServerID || w.ID == t.ID ||
		w.ServerID != t.ServerID || w.ManifestSHA256 != t.ManifestSHA256 || w.Scope != t.Scope || w.NodeID != t.NodeID || w.Seat != t.Seat || w.Generation != t.Generation ||
		w.Action != "check" || t.Action != "check" || t.Files != nil || !w.Valid() {
		return false
	}
	switch r.Action {
	case "stop":
		t.Action = "remove"
	case "start", "probe":
		if !t.ExpiresAt.After(now.Add(10 * time.Minute)) {
			return false
		}
	case "check":
	default:
		return false
	}
	return t.ValidAt(now)
}
func DecodeHADCSRequest(raw []byte, now time.Time) (HADCSRequest, bool) {
	var r HADCSRequest
	if json.Unmarshal(raw, &r) != nil || !r.ValidAt(now) {
		return HADCSRequest{}, false
	}
	expected, err := json.Marshal(r)
	return r, err == nil && bytes.Equal(expected, raw)
}
