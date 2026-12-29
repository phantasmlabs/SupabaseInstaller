package hawriter

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func request(t *testing.T) contracts.HAWriterRequest {
	t.Helper()
	var nonce [16]byte
	rand.Read(nonce[:])
	id := hex.EncodeToString(nonce[:])
	w := contracts.HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("c", 64), Seat: "A", NodeID: "a", Generation: 2, Action: "check", Replication: "strict_sync", MaxConnections: 80,
		Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: 6201}, {NodeID: "c"}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: strings.Repeat("3", 32), ServerID: id, Scope: w.Scope, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, Generation: 2, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	dcs := contracts.HADCSRequest{ID: strings.Repeat("4", 32), Action: "check", Workspace: w, Trust: trust}
	return contracts.HAWriterRequest{ID: strings.Repeat("7", 32), PrimaryID: strings.Repeat("5", 32), SeedID: strings.Repeat("6", 32), DCS: dcs, SystemID: "18446744073709551612", Action: "start", Leader: "B"}
}

func TestHealthRequiresUniqueExpectedLeader(t *testing.T) {
	const body = `HTTP/1.1 200 OK` + "\r\n\r\n" + `{"cluster_statuses":[{"name":"primary","host_statuses":[
 {"hostname":"pg-a","health_status":{"eds_health_status":"HEALTHY","failed_active_health_check":true}},
 {"hostname":"pg-b","health_status":{"eds_health_status":"HEALTHY"}},
 {"hostname":"pg-c","health_status":{"eds_health_status":"HEALTHY","failed_active_health_check":true}}
 ]}]}`
	if !healthy([]byte(body), "B") || healthy([]byte(body), "A") {
		t.Fatal("wrong leader")
	}
	for _, edit := range [][2]string{
		{"200", "503"}, {"primary", "other"}, {"pg-c", "pg-a"}, {"pg-a", "pg-x"}, {"HEALTHY", "UNKNOWN"},
		{"true", "false"}, {`"pg-b","health_status":{`, `"pg-b","health_status":{"failed_active_health_check":true,`},
		{"hostname", "invalid"},
	} {
		if healthy([]byte(strings.Replace(body, edit[0], edit[1], 1)), "B") {
			t.Fatal("accepted invalid response", edit)
		}
	}
}
