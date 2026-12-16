package contracts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

// HATrust is the public receipt. Private material never belongs in Manager
// storage, a server manifest or a client-visible operation response.
type HATrust struct {
	ID             string           `json:"id"`
	ServerID       string           `json:"serverId"`
	ManifestSHA256 string           `json:"manifestSha256"`
	State          string           `json:"state"`
	CreatedAt      time.Time        `json:"createdAt"`
	UpdatedAt      time.Time        `json:"updatedAt"`
	ExpiresAt      time.Time        `json:"expiresAt"`
	Members        [3]HATrustMember `json:"members"`
}

type HATrustMember struct {
	Seat   string `json:"seat"`
	NodeID string `json:"nodeId"`
	State  string `json:"state"`
	SHA256 string `json:"sha256"`
}

// HATrustRequest is sent only to the pinned Agent for this exact generation.
type HATrustRequest struct {
	ID              string            `json:"id"`
	ServerID        string            `json:"serverId"`
	ManifestSHA256  string            `json:"manifestSha256"`
	Scope           string            `json:"scope"`
	Seat            string            `json:"seat"`
	NodeID          string            `json:"nodeId"`
	Generation      int64             `json:"generation"`
	Action          string            `json:"action"`
	SHA256          string            `json:"sha256"`
	ExpiresAt       time.Time         `json:"expiresAt"`
	RequirePostgres bool              `json:"requirePostgres,omitempty"`
	Files           map[string][]byte `json:"files,omitempty"`
}

func (HATrustRequest) Format(w fmt.State, _ rune) {
	_, _ = w.Write([]byte("[redacted HA certificate request]"))
}
func (HATrustRequest) LogValue() slog.Value {
	return slog.StringValue("[redacted HA certificate request]")
}

var HATrustFiles = [...]string{"server-ca.crt", "peer-ca.crt", "client-ca.crt", "server.crt", "server.key", "peer.crt", "peer.key", "gateway.crt", "gateway.key", "client.crt", "client.key"}

var HAPostgresTrustFiles = [...]string{"pg-ca.crt", "pg-server.crt", "pg-server.key"}

// Previously installed etcd-only cohorts keep their original byte-for-byte digest.
func HATrustFileNames(count int) []string {
	switch count {
	case len(HATrustFiles):
		return slices.Clone(HATrustFiles[:])
	case len(HATrustFiles) + len(HAPostgresTrustFiles):
		return slices.Concat(HATrustFiles[:], HAPostgresTrustFiles[:])
	}
	return nil
}

func HATrustDigest(files map[string][]byte) string {
	names := HATrustFileNames(len(files))
	if names == nil {
		return ""
	}
	h := sha256.New()
	for _, name := range names {
		b := files[name]
		if len(b) == 0 || len(b) > 4096 {
			return ""
		}
		fmt.Fprintf(h, "%s:%d:", name, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (r HATrustRequest) VerifyFiles(files map[string][]byte, now time.Time) bool {
	if r.SHA256 == "" || r.SHA256 != HATrustDigest(files) {
		return false
	}
	if len(files) == len(HATrustFiles) {
		return hapki.VerifyMember(files, r.Scope, r.Seat, r.ExpiresAt, now)
	}
	dcs, pg := map[string][]byte{}, map[string][]byte{}
	for _, name := range HATrustFiles {
		dcs[name] = files[name]
	}
	for _, name := range HAPostgresTrustFiles {
		pg[name] = files[name]
	}
	return hapki.VerifyMember(dcs, r.Scope, r.Seat, r.ExpiresAt, now) && hapki.VerifyPostgres(r.Scope, r.Seat, pg, r.ExpiresAt, now) == nil
}

func (r HATrustRequest) ValidAt(now time.Time) bool {
	if (r.RequirePostgres && r.Action != "probe") || !haReservationID.MatchString(r.ID) || !haReservationID.MatchString(r.ServerID) || r.ID == r.ServerID ||
		r.Scope != "sbi-ha-"+r.ServerID || !nodeidentity.ValidFingerprint(r.ManifestSHA256) || !nodeidentity.ValidFingerprint(r.SHA256) ||
		!nodeidentity.ValidName(r.NodeID) || r.NodeID == LocalNodeID || r.Generation < 1 || r.Generation > (1<<53)-1 ||
		(r.Seat != "A" && r.Seat != "B" && r.Seat != "C") || r.ExpiresAt.IsZero() || r.ExpiresAt.Nanosecond() != 0 ||
		r.ExpiresAt.After(now.Add(24*time.Hour)) || (r.Action != "remove" && !r.ExpiresAt.After(now)) {
		return false
	}
	switch r.Action {
	case "install":
		return r.VerifyFiles(r.Files, now)
	case "probe", "check", "remove":
		return r.Files == nil
	}
	return false
}

func DecodeHATrustRequest(raw []byte, now time.Time) (HATrustRequest, bool) {
	var req HATrustRequest
	if jsonv2.Unmarshal(raw, &req, jsonv2.RejectUnknownMembers(true)) != nil || !req.ValidAt(now) {
		return HATrustRequest{}, false
	}
	// Reject explicit null values and alternate encodings in this private protocol.
	expected, err := json.Marshal(req)
	defer clear(expected)
	if err != nil || !bytes.Equal(expected, raw) {
		return HATrustRequest{}, false
	}
	return req, true
}
