package contracts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeidentity"
)

// Ready means all three empty workspaces were verified. It does not
// authorize initialization or imply database health.
type HAWorkspace struct {
	ID             string               `json:"id"`
	ServerID       string               `json:"serverId"`
	ManifestSHA256 string               `json:"manifestSha256"`
	State          string               `json:"state"`
	CreatedAt      time.Time            `json:"createdAt"`
	UpdatedAt      time.Time            `json:"updatedAt"`
	Members        [3]HAWorkspaceMember `json:"members"`
}

type HAWorkspaceMember struct {
	Seat   string `json:"seat"`
	NodeID string `json:"nodeId"`
	State  string `json:"state"`
	SHA256 string `json:"sha256"`
}

// The wire protocol accepts renderer inputs only. The caller cannot provide
// commands, local paths, filenames, arbitrary file contents or secrets.
type HAWorkspaceRequest struct {
	ID             string                `json:"id"`
	ServerID       string                `json:"serverId"`
	Scope          string                `json:"scope"`
	ManifestSHA256 string                `json:"manifestSha256"`
	Seat           string                `json:"seat"`
	NodeID         string                `json:"nodeId"`
	Generation     int64                 `json:"generation"`
	Action         string                `json:"action"`
	SHA256         string                `json:"sha256"`
	Replication    string                `json:"replication"`
	MaxConnections int                   `json:"maxConnections"`
	Placements     [3]haconfig.Placement `json:"placements"`
}

var errWorkspace = errors.New("invalid HA workspace")

// Files deterministically binds each seat to its own operation and Server.
// The deployment must mount the configuration read-only, independently of
// the writable PostgreSQL data, custom configuration and etcd stores.
func (r HAWorkspaceRequest) Files() (map[string][]byte, error) {
	if !haReservationID.MatchString(r.ID) || !haReservationID.MatchString(r.ServerID) || r.ID == r.ServerID ||
		!nodeidentity.ValidFingerprint(r.ManifestSHA256) || r.Scope != "sbi-ha-"+r.ServerID ||
		r.Generation < 1 || r.Generation > 1<<53-1 || (r.Seat != "A" && r.Seat != "B" && r.Seat != "C") {
		return nil, errWorkspace
	}
	i := r.Seat[0] - 'A'
	if r.NodeID != r.Placements[i].NodeID {
		return nil, errWorkspace
	}
	p, err := haconfig.Render(r.Scope, r.Replication, r.MaxConnections, false, r.Placements)
	if err != nil {
		return nil, errWorkspace
	}
	p, err = haconfig.WorkspaceTLS(p)
	if err != nil {
		return nil, errWorkspace
	}
	member := p.Members[i]
	meta, err := json.Marshal(struct {
		Version        int    `json:"version"`
		WorkspaceID    string `json:"workspaceId"`
		ServerID       string `json:"serverId"`
		Scope          string `json:"scope"`
		ManifestSHA256 string `json:"manifestSha256"`
		Seat           string `json:"seat"`
		NodeID         string `json:"nodeId"`
		Generation     int64  `json:"generation"`
		Initialization string `json:"initialization"`
		WriterPort     int    `json:"writerPort"`
	}{1, r.ID, r.ServerID, r.Scope, r.ManifestSHA256, r.Seat, r.NodeID, r.Generation, member.Initialization, member.WriterPort})
	if err != nil {
		return nil, errWorkspace
	}
	args, err := json.Marshal(member.EtcdArgs)
	if err != nil {
		return nil, errWorkspace
	}
	patroni, err := json.Marshal(member.Patroni)
	if err != nil {
		return nil, errWorkspace
	}
	files := map[string][]byte{"member.json": meta, "etcd.json": args, "patroni.json": patroni}
	if member.WriterPort != 0 {
		files["writer.json"] = p.Writer
	}
	return files, nil
}

func HAWorkspaceDigest(files map[string][]byte) string {
	names := []string{"member.json", "etcd.json", "patroni.json"}
	if _, ok := files["writer.json"]; ok {
		names = append(names, "writer.json")
	}
	if len(files) != len(names) {
		return ""
	}
	hash := sha256.New()
	for _, name := range names {
		b := files[name]
		if len(b) == 0 || len(b) > 16<<10 {
			return ""
		}
		fmt.Fprintf(hash, "%s:%d:", name, len(b))
		hash.Write(b)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (r HAWorkspaceRequest) Valid() bool {
	switch r.Action {
	case "probe", "prepare", "check", "remove":
		files, err := r.Files()
		return err == nil && r.SHA256 != "" && HAWorkspaceDigest(files) == r.SHA256
	}
	return false
}

func DecodeHAWorkspaceRequest(raw []byte) (HAWorkspaceRequest, bool) {
	var r HAWorkspaceRequest
	if json.Unmarshal(raw, &r) != nil {
		return HAWorkspaceRequest{}, false
	}
	canonical, err := json.Marshal(r)
	if err != nil || !bytes.Equal(canonical, raw) || !r.Valid() {
		return HAWorkspaceRequest{}, false
	}
	return r, true
}
