package contracts

import (
	"bytes"
	"encoding/json"
)

// HAPurgeRequest binds a destructive request to a single stopped deployment.
// No user-supplied volume name, file path or shell command crosses the wire.
type HAPurgeRequest struct {
	Workspace HAWorkspaceRequest `json:"workspace"`
	RunID     string             `json:"runId"`
	SeedID    string             `json:"seedId"`
	SystemID  string             `json:"systemId"`
	HoldID    string             `json:"holdId"`
	Action    string             `json:"action"`
}

func (r HAPurgeRequest) Valid() bool {
	if r.Action != "probe" && r.Action != "purge" || r.Workspace.Action != "check" || !r.Workspace.Valid() || !ValidPGSystemID(r.SystemID) {
		return false
	}
	seen := map[string]bool{}
	for _, v := range []string{r.Workspace.ServerID, r.Workspace.ID, r.RunID, r.SeedID, r.HoldID} {
		if seen[v] || !haReservationID.MatchString(v) {
			return false
		}
		seen[v] = true
	}
	return true
}

func DecodeHAPurgeRequest(raw []byte) (HAPurgeRequest, bool) {
	var r HAPurgeRequest
	if json.Unmarshal(raw, &r) != nil || !r.Valid() {
		return HAPurgeRequest{}, false
	}
	canonical, e := json.Marshal(r)
	if e != nil || !bytes.Equal(raw, canonical) {
		return HAPurgeRequest{}, false
	}
	return r, true
}
