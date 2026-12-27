package contracts

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"unicode/utf8"

	"supabase-manager/internal/nodeidentity"
)

// HAApp is a public receipt. Credentials are confined to the start RPC.
type HAApp struct {
	AuthManualLinking    bool      `json:"authManualLinking,omitempty"`
	AuthEgress           string    `json:"authEgress,omitempty"`
	AuthAPI              string    `json:"authApi,omitempty"`
	AuthSite             string    `json:"authSite,omitempty"`
	Auth                 int       `json:"auth,omitempty"`
	Storage              int       `json:"storage,omitempty"`
	Supavisor            int       `json:"supavisor,omitempty"`
	StorageBackendSHA256 string    `json:"storageBackendSHA256,omitempty"`
	RequireJWT           bool      `json:"requireJwt,omitempty"`
	ID                   string    `json:"id"`
	ServerID             string    `json:"serverId"`
	PrimaryID            string    `json:"primaryId"`
	SeedID               string    `json:"seedId"`
	DCSID                string    `json:"dcsId"`
	WorkspaceID          string    `json:"workspaceId"`
	ManifestSHA256       string    `json:"manifestSha256"`
	SystemID             string    `json:"systemId"`
	Seat                 string    `json:"seat"`
	NodeID               string    `json:"nodeId"`
	Rest                 int       `json:"rest"`
	Functions            int       `json:"functions"`
	State                string    `json:"state"`
	CreatedAt            time.Time `json:"createdAt"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

const (
	MaxHAFunctionSourceBytes = 16 << 10
	MaxHAFunctionReleases    = 8
)

// HAFunctionRelease identifies a private Edge worker. Source is
// sent only on start, after the Agent has verified the planned placement.
type HAFunctionRelease struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Source []byte `json:"source,omitempty"`
}

func (HAFunctionRelease) Format(w fmt.State, _ rune) {
	_, _ = w.Write([]byte("[redacted HA function release]"))
}
func (HAFunctionRelease) LogValue() slog.Value {
	return slog.StringValue("[redacted HA function release]")
}

func ValidHAFunctionName(name string) bool {
	return ValidateFunctionName(name) == nil && name != "health"
}

func ValidHAFunctionSource(src []byte) bool {
	return validModuleSource(src, MaxHAFunctionSourceBytes)
}

func validModuleSource(src []byte, limit int) bool {
	return len(src) > 0 && len(src) <= limit && utf8.Valid(src) && bytes.IndexByte(src, 0) < 0 && len(bytes.TrimSpace(src)) > 0
}

func (r HAAppRequest) validReleases() bool {
	if len(r.Releases) > MaxHAFunctionReleases || r.RequireJWT && len(r.Releases) == 0 {
		return false
	}
	prev := ""
	for _, f := range r.Releases {
		if f.Name <= prev || !ValidHAFunctionName(f.Name) || !nodeidentity.ValidFingerprint(f.SHA256) {
			return false
		}
		if r.Action == "start" {
			if !ValidHAFunctionArtifact(f.Source) || fmt.Sprintf("%x", sha256.Sum256(f.Source)) != f.SHA256 {
				return false
			}
		} else if f.Source != nil {
			return false
		}
		prev = f.Name
	}
	return true
}

type HAAppRequest struct {
	AuthManualLinking    bool                `json:"authManualLinking,omitempty"`
	AuthEgress           string              `json:"authEgress,omitempty"`
	AuthAPI              string              `json:"authApi,omitempty"`
	AuthSite             string              `json:"authSite,omitempty"`
	PoolerClients        int                 `json:"poolerClients,omitempty"`
	PoolerInternal       int                 `json:"poolerInternal,omitempty"`
	Auth                 int                 `json:"auth,omitempty"`
	Storage              int                 `json:"storage,omitempty"`
	Supavisor            int                 `json:"supavisor,omitempty"`
	StorageBackendSHA256 string              `json:"storageBackendSHA256,omitempty"`
	AuthPool             int                 `json:"authPool,omitempty"`
	StoragePool          int                 `json:"storagePool,omitempty"`
	SupavisorPool        int                 `json:"supavisorPool,omitempty"`
	RequireJWT           bool                `json:"requireJwt,omitempty"`
	ID                   string              `json:"id"`
	PrimaryID            string              `json:"primaryId"`
	SeedID               string              `json:"seedId"`
	SystemID             string              `json:"systemId"`
	Action               string              `json:"action"`
	DCS                  HADCSRequest        `json:"dcs"`
	StandbyID            string              `json:"standbyId,omitempty"`
	Rest                 int                 `json:"rest"`
	Functions            int                 `json:"functions"`
	Pool                 int                 `json:"pool"`
	Hosts                []string            `json:"hosts"`
	Password             string              `json:"password,omitempty"`
	JWTSecret            string              `json:"jwtSecret,omitempty"`
	Releases             []HAFunctionRelease `json:"releases,omitempty"`
}

func (HAAppRequest) Format(w fmt.State, _ rune) { _, _ = w.Write([]byte("[redacted HA app request]")) }
func (HAAppRequest) LogValue() slog.Value       { return slog.StringValue("[redacted HA app request]") }
func (r HAAppRequest) ValidAt(now time.Time) bool {
	if (r.AuthManualLinking && r.AuthAPI == "") || !ValidAuthOrigins(r.Auth, r.AuthAPI, r.AuthSite, r.AuthEgress) {
		return false
	}
	d := r.DCS
	w := d.Workspace
	if r.Supavisor == 0 && (r.PoolerClients != 0 || r.PoolerInternal != 0) || r.Supavisor > 0 && (r.PoolerClients < 1 || r.PoolerClients > 100000 || r.PoolerInternal < 1 || r.PoolerInternal > 100000) {
		return false
	}
	for _, pair := range [][2]int{{r.Auth, r.AuthPool}, {r.Storage, r.StoragePool}, {r.Supavisor, r.SupavisorPool}} {
		if pair[0] < 0 || pair[0] > 100 || pair[1] < 0 || pair[1] > 100000 || (pair[0] == 0) != (pair[1] == 0) {
			return false
		}
	}
	if r.Storage == 0 && r.StorageBackendSHA256 != "" || r.Storage > 0 && !nodeidentity.ValidFingerprint(r.StorageBackendSHA256) {
		return false
	}
	if !r.validReleases() || !d.ValidAt(now) || !ValidPGSystemID(r.SystemID) || r.Rest < 1 || r.Rest > 100 || r.Functions < 1 || r.Functions > 100 || r.Pool < 1 || r.Pool > 100000 {
		return false
	}
	var hosts []string
	for i, p := range w.Placements {
		if p.WriterPort > 0 {
			hosts = append(hosts, "writer-"+string(rune('a'+i)))
		}
	}
	if len(hosts) < 2 || !slices.Equal(hosts, r.Hosts) {
		return false
	}
	ids := []string{r.ID, r.PrimaryID, r.SeedID, d.ID, w.ID, w.ServerID, d.Trust.ID}
	if w.Seat != "A" {
		ids = append(ids, r.StandbyID)
	} else if r.StandbyID != "" {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !haReservationID.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	if r.Action != "start" && (r.Password != "" || r.JWTSecret != "") {
		return false
	}
	if r.Action == "stop" {
		return d.Action == "stop"
	}
	if d.Action != "check" {
		return false
	}
	if r.Action == "check" {
		return true
	}
	if !d.Trust.ExpiresAt.After(now.Add(10 * time.Minute)) {
		return false
	}
	if r.Action == "probe" {
		return true
	}
	if r.Action != "start" || r.Password == r.JWTSecret {
		return false
	}
	for _, v := range []string{r.Password, r.JWTSecret} {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(v)
		clear(raw)
		if err != nil || len(raw) != 32 || len(v) != 43 {
			return false
		}
	}
	return true
}
func DecodeHAAppRequest(raw []byte, now time.Time) (HAAppRequest, bool) {
	var r HAAppRequest
	if json.Unmarshal(raw, &r) != nil || !r.ValidAt(now) {
		return HAAppRequest{}, false
	}
	b, err := json.Marshal(r)
	defer clear(b)
	if err != nil || !bytes.Equal(raw, b) {
		return HAAppRequest{}, false
	}
	return r, true
}

func (a HAApp) MatchesServices(replicas map[string]int) bool {
	for service, n := range map[string]int{"auth": a.Auth, "storage": a.Storage, "supavisor": a.Supavisor} {
		if n < 0 || n > 100 || n != 0 && n != replicas[service] {
			return false
		}
	}
	return a.Storage == 0 && a.StorageBackendSHA256 == "" || a.Storage > 0 && nodeidentity.ValidFingerprint(a.StorageBackendSHA256)
}
