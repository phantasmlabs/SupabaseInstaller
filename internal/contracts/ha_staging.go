package contracts

import "time"

// HAStage records the progress of a single attempt. Its ID is never reused,
// even when the same reservation is staged again after rollback.
type HAStage struct {
	ID            string           `json:"id"`
	ReservationID string           `json:"reservationId"`
	State         string           `json:"state"`
	CreatedAt     time.Time        `json:"createdAt"`
	UpdatedAt     time.Time        `json:"updatedAt"`
	ExpiresAt     time.Time        `json:"expiresAt"`
	Members       [3]HAStageMember `json:"members"`
}
type HAStageMember struct {
	Seat   string `json:"seat"`
	NodeID string `json:"nodeId"`
	State  string `json:"state"`
	SHA256 string `json:"sha256"`
}
