package contracts

import "time"

// HAFunctionVersion is safe to list. Active means selected for the next
// application start, not that a worker is currently serving traffic.
type HAFunctionVersion struct {
	OperationID string    `json:"operationId,omitempty"`
	ServerID    string    `json:"serverId"`
	Name        string    `json:"name"`
	SHA256      string    `json:"sha256"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"createdAt"`
}
