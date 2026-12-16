package contracts

import (
	"bytes"
	"encoding/json"
	"time"
)

// HAWriter is a public receipt. Port is internal to the allocated network.
type HAWriter struct {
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
	Port           int       `json:"port"`
	State          string    `json:"state"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type HAWriterRequest struct {
	ID        string       `json:"id"`
	PrimaryID string       `json:"primaryId"`
	SeedID    string       `json:"seedId"`
	SystemID  string       `json:"systemId"`
	Action    string       `json:"action"`
	DCS       HADCSRequest `json:"dcs"`
	StandbyID string       `json:"standbyId,omitempty"`
	Leader    string       `json:"leader,omitempty"`
}

func (r HAWriterRequest) ValidAt(now time.Time) bool {
	d := r.DCS
	w := d.Workspace
	if !d.ValidAt(now) || !ValidPGSystemID(r.SystemID) || w.Placements[w.Seat[0]-'A'].WriterPort <= 0 {
		return false
	}
	ids := []string{r.ID, r.PrimaryID, r.SeedID, d.ID, w.ID, w.ServerID, d.Trust.ID}
	if w.Seat != "A" {
		ids = append(ids, r.StandbyID)
	} else if r.StandbyID != "" {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !haReservationID.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	if r.Action == "stop" {
		return d.Action == "stop" && r.Leader == ""
	}
	if d.Action != "check" || r.Leader != "A" && r.Leader != "B" && r.Leader != "C" {
		return false
	}
	return r.Action == "check" || (r.Action == "probe" || r.Action == "start") && d.Trust.ExpiresAt.After(now.Add(10*time.Minute))
}

func DecodeHAWriterRequest(raw []byte, now time.Time) (HAWriterRequest, bool) {
	var r HAWriterRequest
	if json.Unmarshal(raw, &r) != nil || !r.ValidAt(now) {
		return HAWriterRequest{}, false
	}
	b, err := json.Marshal(r)
	return r, err == nil && bytes.Equal(raw, b)
}
