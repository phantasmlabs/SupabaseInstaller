package contracts

import (
	"encoding/json"
	"reflect"
	"regexp"
	"time"

	"supabase-manager/internal/nodeidentity"
)

const HAPrepareTTL = 15 * time.Minute

var haReservationID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// HAPrepareRequest describes one seat of a Manager reservation. A successful
// check records no state on the Agent and grants no permission to deploy.
type HAPrepareRequest struct {
	ReservationID string         `json:"reservationId"`
	NodeID        string         `json:"nodeId"`
	Generation    int64          `json:"generation"`
	Seat          string         `json:"seat"`
	AgentSHA256   string         `json:"agentSha256"`
	ExpiresAt     time.Time      `json:"expiresAt"`
	Ports         map[string]int `json:"ports"`
	Services      map[string]int `json:"services"`
	FreeCores     int            `json:"freeCores"`
	FreeMemoryGiB int            `json:"freeMemoryGiB"`
	FreeDiskGiB   int            `json:"freeDiskGiB"`
}

func (r HAPrepareRequest) ValidAt(now time.Time) bool {
	if !haReservationID.MatchString(r.ReservationID) || !nodeidentity.ValidName(r.NodeID) || r.NodeID == LocalNodeID ||
		r.Generation < 1 || r.Generation > (1<<53)-1 || (r.Seat != "A" && r.Seat != "B" && r.Seat != "C") ||
		!nodeidentity.ValidFingerprint(r.AgentSHA256) || !r.ExpiresAt.After(now) || r.ExpiresAt.After(now.Add(HAPrepareTTL)) ||
		r.Ports == nil || len(r.Ports) > 4 || len(r.Services) != 6 {
		return false
	}
	for _, n := range []int{r.FreeCores, r.FreeMemoryGiB, r.FreeDiskGiB} {
		if n < 1 || n > 100000 {
			return false
		}
	}
	for _, name := range []string{"gateway", "postgrest", "auth", "storage", "functions", "supavisor"} {
		if count, ok := r.Services[name]; !ok || count < 0 || count > 100 {
			return false
		}
	}
	seen := make(map[int]bool)
	for name, port := range r.Ports {
		switch name {
		case "http", "session", "transaction", "writer":
		default:
			return false
		}
		if port < 1 || port > 65535 || seen[port] {
			return false
		}
		seen[port] = true
	}
	return true
}

// Match the closed JSON shape of the preflight plan. In particular a null
// replica count must not be silently interpreted as zero.
func DecodeHAPrepareRequest(raw []byte, now time.Time) (HAPrepareRequest, bool) {
	var r HAPrepareRequest
	var supplied, canonical any
	if rejectDuplicateJSONKeys(raw) != nil || json.Unmarshal(raw, &r) != nil || !r.ValidAt(now) ||
		json.Unmarshal(raw, &supplied) != nil {
		return HAPrepareRequest{}, false
	}
	data, err := json.Marshal(r)
	if err != nil || json.Unmarshal(data, &canonical) != nil || !reflect.DeepEqual(supplied, canonical) {
		return HAPrepareRequest{}, false
	}
	return r, true
}
