package httpapi

type auditEvent struct {
	ID       string `json:"id"`
	Actor    string `json:"actor"`
	Action   string `json:"action"`
	At       int64  `json:"at"`
	Finished int64  `json:"finished,omitempty"`
	Outcome  string `json:"outcome"`
	Details  string `json:"details,omitempty"`
}
