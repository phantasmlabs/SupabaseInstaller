package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClusterBackupRequest(t *testing.T) {
	id := strings.Repeat("a", 32)
	for body, want := range map[string]ClusterBackupRequest{
		"{}":                {},
		`{"scope":"joint"}`: {Scope: "joint"},
		`{"scope":"jointRestore","point":"` + id + `"}`: {Scope: "jointRestore", Point: id},
	} {
		var req ClusterBackupRequest
		if err := json.Unmarshal([]byte(body), &req); err != nil || req != want {
			t.Errorf("unexpected request %#v: %v", req, err)
		}
	}
	for _, body := range []string{"null", "[]", `{"scope":"jointRestore"}`, `{"scope":"joint","point":""}`,
		`{"scope":"joint","scope":"joint"}`, `{"scope":"jointRestore","point":"set-aaaaaaaaaaaaaaaa"}`,
		`{"scope":"joint","key":"/tmp/key"}`, `{"scope":"jointRestore","point":"` + id + `","node":"other"}`,
		`{"scope":"jointRestore","point":"../path"}`, `{"scope":"local"}`, `{"Scope":"joint"}`} {
		var req ClusterBackupRequest
		if json.Unmarshal([]byte(body), &req) == nil {
			t.Error("unexpected cluster request accepted")
		}
	}
}
