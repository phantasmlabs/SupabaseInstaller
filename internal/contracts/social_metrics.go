package contracts

import (
	_ "embed"
	"strings"
	"time"
)

type LoginDay struct {
	Day      string `json:"day_utc"`
	Provider string `json:"provider"`
	Logins   int64  `json:"logins"`
	Users    int64  `json:"unique_users"`
	Links    int64  `json:"recorded_links"`
	Unlinks  int64  `json:"recorded_unlinks"`
}

type LoginReport struct {
	Days []LoginDay `json:"days"`
}

func (r LoginReport) Valid() bool {
	// A rolling 30-day window spans up to 31 UTC dates across six providers.
	if r.Days == nil || len(r.Days) > 31*6 {
		return false
	}
	seen := map[string]bool{}
	for _, row := range r.Days {
		name, ok := strings.CutPrefix(row.Provider, "custom:")
		_, err := time.Parse(time.DateOnly, row.Day)
		key := row.Day + row.Provider
		if !ok || SocialProviderName(name) == "" || err != nil || seen[key] || row.Users < 0 || row.Logins < row.Users || row.Links < 0 || row.Unlinks < 0 {
			return false
		}
		seen[key] = true
	}
	return true
}

//go:embed social-audit.sql
var loginSQL string

func LoginSQL() string { return strings.TrimSuffix(strings.TrimSpace(loginSQL), ";") }

// The report RPC has no operation, credential, or SQL parameters.
type HALoginQuery struct {
	PrimaryID string       `json:"primaryId"`
	StandbyID string       `json:"standbyId,omitempty"`
	SeedID    string       `json:"seedId"`
	SystemID  string       `json:"systemId"`
	DCS       HADCSRequest `json:"dcs"`
}

func (q HALoginQuery) ValidAt(now time.Time) bool {
	if q.DCS.Workspace.Seat == "A" {
		return q.StandbyID == "" && (HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, Action: "check", DCS: q.DCS}).ValidAt(now)
	}
	return (HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, Action: "check", DCS: q.DCS}).ValidAt(now)
}
