package contracts

import (
	"bytes"
	"encoding/json"
	"time"
)

// Leader is the last confirmed writer. During a switch neither endpoint
// should be advertised until the three live roles agree again.
type HASwitch struct {
	ID        string    `json:"id"`
	ServerID  string    `json:"serverId"`
	PrimaryID string    `json:"primaryId"`
	SystemID  string    `json:"systemId"`
	Leader    string    `json:"leader"`
	Target    string    `json:"target"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type HASwitchRequest struct {
	ID        string       `json:"id"`
	Epoch     int64        `json:"epoch"`
	PrimaryID string       `json:"primaryId"`
	StandbyID string       `json:"standbyId,omitempty"`
	SeedID    string       `json:"seedId"`
	SystemID  string       `json:"systemId"`
	Action    string       `json:"action"`
	Leader    string       `json:"leader"`
	Target    string       `json:"target"`
	DCS       HADCSRequest `json:"dcs"`
}

func (r HASwitchRequest) ValidAt(now time.Time) bool {
	d := r.DCS
	seat := d.Workspace.Seat
	validSeat := func(s string) bool { return s == "A" || s == "B" || s == "C" }
	if !validSeat(r.Leader) || !validSeat(r.Target) || !ValidPGSystemID(r.SystemID) || d.Action != "check" || !d.ValidAt(now) || r.Epoch <= 0 || r.Epoch > now.Add(5*time.Minute).UnixNano() {
		return false
	}
	ids := []string{r.ID, r.PrimaryID, r.SeedID, d.ID, d.Workspace.ID, d.Workspace.ServerID, d.Trust.ID}
	if seat != "A" {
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
	if r.Action == "inspect" || r.Action == "ready" || r.Action == "confirmed" {
		return r.Leader == r.Target
	}
	if r.Action == "disable" {
		return r.Leader == r.Target && seat != r.Leader
	}
	if r.Action == "enable" && r.Leader == r.Target {
		return seat == r.Target
	}
	if r.Leader == r.Target || r.Leader != "A" && r.Target != "A" {
		return false
	}
	switch r.Action {
	case "enable":
		return seat == r.Target
	case "exclude":
		return seat != r.Target && seat != r.Leader && d.Workspace.Replication == "strict_sync"
	case "switch":
		return seat == r.Leader
	}
	return false
}

func DecodeHASwitchRequest(raw []byte, now time.Time) (HASwitchRequest, bool) {
	var q HASwitchRequest
	if json.Unmarshal(raw, &q) != nil || !q.ValidAt(now) {
		return HASwitchRequest{}, false
	}
	expected, err := json.Marshal(q)
	return q, err == nil && bytes.Equal(raw, expected)
}
