package contracts

import (
	"time"

	"supabase-manager/internal/haconfig"
)

// HAReservation is a short-lived Manager claim. It never authorizes deployment.
type HAReservation struct {
	ID        string            `json:"id"`
	Plan      HAPreflightPlan   `json:"plan"`
	Report    HAPreflightReport `json:"report"`
	CreatedAt time.Time         `json:"createdAt"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

func (p HAPreflightPlan) MemberPorts(index int) map[string]int {
	m, i := p.Members[index], p.Ingress
	ports := map[string]int{}
	if m.HTTP {
		ports["http"] = i.HTTPPort
	}
	if m.SQL {
		ports["session"], ports["transaction"] = i.SessionPort, i.TransactionPort
	}
	if m.Writer {
		ports["writer"] = i.WriterPort
	}
	return ports
}

type HAVerification struct {
	DatabasePreview *haconfig.Preview  `json:"databasePreview,omitempty"`
	Report          HAPreflightReport  `json:"report"`
	Verified        bool               `json:"verified"`
	Members         []HAVerifiedMember `json:"members"`
}

type HAVerifiedMember struct {
	NodeID   string         `json:"nodeId"`
	Seat     string         `json:"seat"`
	Services map[string]int `json:"services"`
	Ports    map[string]int `json:"ports"`
	Verified bool           `json:"verified"`
	Message  string         `json:"message"`
}
