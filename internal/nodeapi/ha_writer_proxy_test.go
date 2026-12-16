package nodeapi

import (
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestWriterPinSurvivesLeaderChange(t *testing.T) {
	q := contracts.HAWriterRequest{ID: "writer", PrimaryID: "primary", StandbyID: "standby", Action: "start", Leader: "A", DCS: contracts.HADCSRequest{Action: "check"}}
	first := writerProof(q)
	q.Leader, q.Action = "C", "check"
	if writerProof(q) != first {
		t.Fatal("leader change broke proxy pin")
	}
	q.Action, q.DCS.Action, q.Leader = "stop", "stop", ""
	if writerProof(q) != first {
		t.Fatal("shutdown changed proxy pin")
	}
	q.StandbyID = "replacement"
	if writerProof(q) == first {
		t.Fatal("new standby reused old proxy pin")
	}
}

func TestWriterRequiresExplicitImage(t *testing.T) {
	for _, id := range []string{"", "off", "envoy:latest", strings.Repeat("f", 64), "sha256:" + strings.Repeat("A", 64)} {
		t.Setenv("NODE_HA_WRITER_IMAGE", id)
		if writerEnabled() {
			t.Fatal("unexpected SQL access")
		}
	}
	t.Setenv("NODE_HA_WRITER_IMAGE", "sha256:"+strings.Repeat("a", 64))
	if !writerEnabled() {
		t.Fatal("valid image rejected")
	}
}
