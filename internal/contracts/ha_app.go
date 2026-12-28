package contracts

type HAAppRequest struct {
	PrimaryID string       `json:"primaryId"`
	SeedID    string       `json:"seedId"`
	SystemID  string       `json:"systemId"`
	DCS       HADCSRequest `json:"dcs"`
	StandbyID string       `json:"standbyId,omitempty"`
}
