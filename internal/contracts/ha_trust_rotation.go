package contracts

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"time"

	"supabase-manager/internal/nodeidentity"
)

// HATrustRotationRequest only references previously delivered generations.
// Both nested requests must be checks, so the wire format never needs keys.
type HATrustRotationRequest struct {
	Current HATrustRequest `json:"current"`
	Next    HATrustRequest `json:"next"`
	Action  string         `json:"action"`
	Digest  string         `json:"digest,omitempty"`
}

func (r HATrustRotationRequest) ValidAt(now time.Time) bool {
	a, b := r.Current, r.Next
	if a.Action != "check" || b.Action != "check" || !a.ValidAt(now) || !b.ValidAt(now) ||
		a.ID == b.ID || a.NodeID != b.NodeID || a.Generation != b.Generation || a.ServerID != b.ServerID ||
		a.Seat != b.Seat || a.ManifestSHA256 != b.ManifestSHA256 || !a.ExpiresAt.Before(b.ExpiresAt) {
		return false
	}
	return r.Action == "stage" && r.Digest == "" || r.Action == "check" && nodeidentity.ValidFingerprint(r.Digest)
}

func DecodeHATrustRotationRequest(raw []byte, now time.Time) (HATrustRotationRequest, bool) {
	var r HATrustRotationRequest
	if jsonv2.Unmarshal(raw, &r, jsonv2.RejectUnknownMembers(true)) != nil || !r.ValidAt(now) {
		return HATrustRotationRequest{}, false
	}
	encoded, err := json.Marshal(r)
	if err != nil || !bytes.Equal(encoded, raw) {
		return HATrustRotationRequest{}, false
	}
	return r, true
}
