package contracts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeidentity"
)

// HAStageRequest carries inputs to the embedded renderer. A caller cannot
// supply file bytes, a destination, credentials or an executable command.
type HAStageRequest struct {
	Action         string                `json:"action"`
	AttemptID      string                `json:"attemptId"`
	Prepare        HAPrepareRequest      `json:"prepare"`
	Replication    string                `json:"replication"`
	MaxConnections int                   `json:"maxConnections"`
	Restoring      bool                  `json:"restoring"`
	Placements     [3]haconfig.Placement `json:"placements"`
	SHA256         string                `json:"sha256"`
}

var errInvalidHAStage = errors.New("invalid HA stage request")

// Artifact is independent of the current time and action so a retry can
// authenticate the original file after its reservation has expired.
func (r HAStageRequest) Artifact() ([]byte, error) {
	p := r.Prepare
	p.ExpiresAt = p.ExpiresAt.UTC()
	if !haReservationID.MatchString(r.AttemptID) || p.ExpiresAt.IsZero() || !p.ValidAt(p.ExpiresAt.Add(-HAPrepareTTL)) {
		return nil, errInvalidHAStage
	}
	preview, err := haconfig.Render("sbi-ha-"+p.ReservationID, r.Replication, r.MaxConnections, r.Restoring, r.Placements)
	if err != nil {
		return nil, errInvalidHAStage
	}
	member := preview.Members[p.Seat[0]-'A']
	if member.Seat != p.Seat || member.NodeID != p.NodeID || member.WriterPort != p.Ports["writer"] {
		return nil, errInvalidHAStage
	}
	var writer json.RawMessage
	if member.WriterPort != 0 {
		writer = preview.Writer
	}
	return json.Marshal(struct {
		HAPrepareRequest
		AttemptID      string          `json:"attemptId"`
		Scope          string          `json:"scope"`
		Replication    string          `json:"replication"`
		MaxConnections int             `json:"maxConnections"`
		Restoring      bool            `json:"restoring"`
		Member         haconfig.Member `json:"member"`
		Writer         json.RawMessage `json:"writer,omitempty"`
	}{p, r.AttemptID, preview.Scope, preview.Replication, r.MaxConnections, r.Restoring, member, writer})
}

func (r HAStageRequest) CheckedArtifact(now time.Time) ([]byte, error) {
	switch r.Action {
	case "probe", "stage", "check":
		if !r.Prepare.ValidAt(now) {
			return nil, errInvalidHAStage
		}
	case "discard":
		// A newer Agent may have a different renderer. Authenticate the
		// old bytes on disk by their original digest and immutable identity.
		p := r.Prepare
		if !haReservationID.MatchString(r.AttemptID) || !nodeidentity.ValidFingerprint(r.SHA256) ||
			p.ExpiresAt.IsZero() || p.ExpiresAt.After(now.Add(HAPrepareTTL)) || !p.ValidAt(p.ExpiresAt.Add(-HAPrepareTTL)) ||
			r.MaxConnections < 1 || r.MaxConnections > 100000 || (r.Replication != "async" && r.Replication != "strict_sync") {
			return nil, errInvalidHAStage
		}
		seat := r.Placements[p.Seat[0]-'A']
		if seat.NodeID != p.NodeID || seat.WriterPort != p.Ports["writer"] {
			return nil, errInvalidHAStage
		}
		return nil, nil
	default:
		return nil, errInvalidHAStage
	}
	data, err := r.Artifact()
	sum := sha256.Sum256(data)
	if err != nil || hex.EncodeToString(sum[:]) != r.SHA256 {
		return nil, errInvalidHAStage
	}
	return data, nil
}

// Require the exact wire shape including the three placements. JSON's
// default array decoder would otherwise silently discard a fourth seat.
func DecodeHAStageRequest(raw []byte, now time.Time) (HAStageRequest, bool) {
	var req HAStageRequest
	var supplied, canonical any
	if rejectDuplicateJSONKeys(raw) != nil || json.Unmarshal(raw, &req) != nil || json.Unmarshal(raw, &supplied) != nil {
		return HAStageRequest{}, false
	}
	data, err := json.Marshal(req)
	if err != nil || json.Unmarshal(data, &canonical) != nil || !reflect.DeepEqual(supplied, canonical) {
		return HAStageRequest{}, false
	}
	if _, err := req.CheckedArtifact(now); err != nil {
		return HAStageRequest{}, false
	}
	return req, true
}
