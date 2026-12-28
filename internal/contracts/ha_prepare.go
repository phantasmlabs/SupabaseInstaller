package contracts

import (
	"regexp"
	"time"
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
