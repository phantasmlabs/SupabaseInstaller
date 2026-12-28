package contracts

import (
	"time"

	"supabase-manager/internal/haconfig"
)

// HAAllocation owns the three sets of Manager claims after the planning lease
// is consumed. It never indicates that a database exists or may accept traffic.
type HAAllocation struct {
	ID           string           `json:"id"`
	StageID      string           `json:"stageId"`
	Scope        string           `json:"scope"`
	State        string           `json:"state"`
	ConfigSHA256 string           `json:"configSha256"`
	CreatedAt    time.Time        `json:"createdAt"`
	Plan         HAPreflightPlan  `json:"plan"`
	Members      [3]HAStageMember `json:"members"`
	Database     haconfig.Preview `json:"database"`
}

type HAStageMember struct {
	Seat   string `json:"seat"`
	NodeID string `json:"nodeId"`
	State  string `json:"state"`
	SHA256 string `json:"sha256"`
}
