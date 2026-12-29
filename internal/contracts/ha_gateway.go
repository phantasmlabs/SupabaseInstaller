package contracts

import (
	"bytes"
	"encoding/json"
	"time"
)

type HAGateway struct {
	LocalOnly bool      `json:"localOnly,omitempty"`
	PerSeat   bool      `json:"perSeat,omitempty"`
	ID        string    `json:"id"`
	ServerID  string    `json:"serverId"`
	PrimaryID string    `json:"primaryId"`
	Seat      string    `json:"seat"`
	NodeID    string    `json:"nodeId"`
	State     string    `json:"state"`
	Apps      []HAApp   `json:"apps"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// HAGatewayRequest carries placement facts only. Agents derive Envoy's entire
// bootstrap locally and never accept an arbitrary configuration or target.
type HAGatewayRequest struct {
	PerSeat bool         `json:"perSeat,omitempty"`
	ID      string       `json:"id"`
	Action  string       `json:"action"`
	App     HAAppRequest `json:"app"`
	Apps    []HAApp      `json:"apps"`
}

func (r HAGatewayRequest) ValidAt(now time.Time) bool {
	q := r.App
	w := q.DCS.Workspace
	if len(r.Apps) < 1 || len(r.Apps) > 3 || !haReservationID.MatchString(r.ID) || !q.ValidAt(now) {
		return false
	}
	switch r.Action {
	case "stop":
		if q.Action != "stop" {
			return false
		}
	case "start", "probe":
		if !q.DCS.Trust.ExpiresAt.After(now.Add(10 * time.Minute)) {
			return false
		}
		fallthrough
	case "check":
		if q.Action != "check" {
			return false
		}
	default:
		return false
	}
	used := map[string]bool{w.ServerID: true, w.ID: true, q.DCS.ID: true, q.DCS.Trust.ID: true, q.PrimaryID: true, q.SeedID: true, q.StandbyID: true}
	if used[r.ID] {
		return false
	}
	used[r.ID] = true
	local := false
	prev := ""
	var manualLinking bool
	var authOrigins [3]string
	hasAuth := false
	for _, a := range r.Apps {
		if (a.AuthManualLinking && a.AuthAPI == "") || !ValidAuthOrigins(a.Auth, a.AuthAPI, a.AuthSite, a.AuthEgress) {
			return false
		}
		if a.Auth > 0 {
			origins := [3]string{a.AuthAPI, a.AuthSite, a.AuthEgress}
			if hasAuth && (authOrigins != origins || manualLinking != a.AuthManualLinking) {
				return false
			}
			manualLinking = a.AuthManualLinking
			authOrigins, hasAuth = origins, true
		}
		if !haReservationID.MatchString(a.ID) || used[a.ID] || a.State != "running" || a.RequireJWT != q.RequireJWT || a.Seat <= prev || len(a.Seat) != 1 || a.Seat < "A" || a.Seat > "C" ||
			a.NodeID != w.Placements[a.Seat[0]-'A'].NodeID || a.ServerID != w.ServerID || a.WorkspaceID != w.ID || a.ManifestSHA256 != w.ManifestSHA256 ||
			a.PrimaryID != q.PrimaryID || a.SeedID != q.SeedID || a.DCSID != q.DCS.ID || a.SystemID != q.SystemID || a.Rest < 1 || a.Rest > 100 || a.Functions < 1 || a.Functions > 100 {
			return false
		}
		used[a.ID] = true
		prev = a.Seat
		if a.Seat == w.Seat {
			local = a.ID == q.ID && a.Rest == q.Rest && a.Functions == q.Functions && a.Auth == q.Auth && a.AuthManualLinking == q.AuthManualLinking && a.AuthEgress == q.AuthEgress && a.AuthAPI == q.AuthAPI && a.AuthSite == q.AuthSite && a.Storage == q.Storage && a.StorageBackendSHA256 == q.StorageBackendSHA256 && a.Supavisor == q.Supavisor
		}
	}
	return local
}

func DecodeHAGatewayRequest(raw []byte, now time.Time) (HAGatewayRequest, bool) {
	var q HAGatewayRequest
	if json.Unmarshal(raw, &q) != nil || !q.ValidAt(now) {
		return HAGatewayRequest{}, false
	}
	b, err := json.Marshal(q)
	return q, err == nil && bytes.Equal(b, raw)
}
