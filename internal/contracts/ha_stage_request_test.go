package contracts

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/haconfig"
)

func stageInput(t *testing.T) HAStageRequest {
	t.Helper()
	r := HAStageRequest{Action: "stage", AttemptID: strings.Repeat("a", 32), Replication: "strict_sync", MaxConnections: 250,
		Placements: [3]haconfig.Placement{{NodeID: "host-a", WriterPort: 9000}, {NodeID: "host-b"}, {NodeID: "host-c", WriterPort: 9000}},
		Prepare: HAPrepareRequest{ReservationID: strings.Repeat("b", 32), Seat: "B", NodeID: "host-b", Generation: 3,
			ExpiresAt: time.Now().UTC().Add(time.Minute), AgentSHA256: strings.Repeat("c", 64),
			Ports: map[string]int{"http": 8001}, FreeCores: 1, FreeMemoryGiB: 2, FreeDiskGiB: 10,
			Services: map[string]int{"gateway": 1, "postgrest": 0, "auth": 0, "storage": 0, "functions": 0, "supavisor": 0}},
	}
	data, err := r.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	r.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	return r
}

func TestHAStageOnlyRendersTheSelectedMember(t *testing.T) {
	r := stageInput(t)
	want, _ := r.Artifact()
	for _, action := range []string{"probe", "stage", "check", "discard"} {
		r.Action = action
		got, err := r.Artifact()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s changed artifact", action)
		}
		raw, _ := json.Marshal(r)
		if _, ok := DecodeHAStageRequest(raw, time.Now()); !ok {
			t.Fatalf("rejected %s", action)
		}
	}
	for _, forbidden := range []string{`"action":`, `"sha256":`, `"writer":`, "host-a", "host-c", "password", "authentication", `"members":`, `"placements":`} {
		if bytes.Contains(want, []byte(forbidden)) {
			t.Fatalf("unexpected data in seat B: %s", forbidden)
		}
	}
	for _, required := range []string{`"nodeId":"host-b"`, `"generation":3`, `"initialization":"standby_clone"`, r.AttemptID, "sbi-ha-" + r.Prepare.ReservationID} {
		if !bytes.Contains(want, []byte(required)) {
			t.Fatalf("missing %s", required)
		}
	}
	r.Prepare.Seat, r.Prepare.NodeID, r.Prepare.Ports["writer"], r.Restoring = "A", "host-a", 9000, true
	got, err := r.Artifact()
	if err != nil || !bytes.Contains(got, []byte(`"writer":{"static_resources"`)) || !bytes.Contains(got, []byte(`"initialization":"restore"`)) {
		t.Fatalf("missing writer or restore mode: %v", err)
	}
}

func TestHAStageRejectsChangedOrAmbiguousRequests(t *testing.T) {
	for _, change := range []func(*HAStageRequest){
		func(r *HAStageRequest) { r.Action = "run" },
		func(r *HAStageRequest) { r.AttemptID = "../../outside" },
		func(r *HAStageRequest) { r.Prepare.Seat = "D" },
		func(r *HAStageRequest) { r.Prepare.NodeID = "host-c" },
		func(r *HAStageRequest) { r.Placements[1].WriterPort = 9000 },
		func(r *HAStageRequest) { r.Prepare.Generation++ },
		func(r *HAStageRequest) { r.Prepare.Services["gateway"]++ },
		func(r *HAStageRequest) { r.Prepare.Ports["http"]++ },
		func(r *HAStageRequest) { r.Replication = "off" },
		func(r *HAStageRequest) { r.MaxConnections++ },
		func(r *HAStageRequest) { r.SHA256 = strings.Repeat("f", 64) },
	} {
		r := stageInput(t)
		change(&r)
		if _, err := r.CheckedArtifact(time.Now()); err == nil {
			t.Fatal("changed stage was accepted")
		}
	}
	r := stageInput(t)
	raw, _ := json.Marshal(r)
	body := string(raw)
	for _, altered := range []string{
		strings.Replace(body, `"action":`, `"extra":"file","action":`, 1),
		strings.Replace(body, `"seat":`, `"Seat":`, 1),
		strings.Replace(body, `"seat":`, `"seat":"A","seat":`, 1),
		strings.Replace(body, `"restoring":false`, `"restoring":null`, 1),
		strings.Replace(body, `],"sha256"`, `,{}],"sha256"`, 1),
		body + "{}",
	} {
		if _, ok := DecodeHAStageRequest([]byte(altered), time.Now()); ok {
			t.Fatal("ambiguous stage input was accepted")
		}
	}
}
