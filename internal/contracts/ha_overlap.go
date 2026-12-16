package contracts

// HATrustRotation is a candidate cohort. Only the public delivery receipt and
// overlap fingerprints survive restart. It never designates an active CA set.
type HATrustRotation struct {
	CurrentID string    `json:"currentId"`
	Next      HATrust   `json:"next"`
	Digests   [3]string `json:"digests"`
}
