package contracts

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDeploymentDefaultsOnlyOnCreate(t *testing.T) {
	for _, raw := range []string{`{}`, `{"deployment":{"mode":"standalone"}}`} {
		var draft ProjectDraft
		if err := json.Unmarshal([]byte(raw), &draft); err != nil {
			t.Fatal(err)
		}
		if err := draft.Deployment.ValidateCreate(); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(draft)
		if err != nil || strings.Contains(string(body), `"deployment"`) != (raw != "{}") {
			t.Fatalf("deployment presence changed for %s: %v", raw, err)
		}
	}
	for _, value := range []string{`null`, `{}`, `{"mode":""}`, `{"mode":null}`, `{"mode":"standalone","nodeId":"local"}`, `{"mode":"ha","mode":"standalone"}`} {
		var draft ProjectDraft
		if err := json.Unmarshal([]byte(`{"deployment":`+value+`}`), &draft); err == nil {
			t.Errorf("accepted malformed deployment %s", value)
		}
	}
	for _, mode := range []DeploymentMode{DeploymentModeHA, "cluster", "STANDALONE", "custom"} {
		if err := (DeploymentDraft{Mode: mode}).ValidateCreate(); err == nil {
			t.Errorf("accepted unavailable mode %q", mode)
		}
	}
}

func TestDeploymentRequiresKnownRuntimeTarget(t *testing.T) {
	local := LocalDeployment()
	if err := local.ValidateLocal(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []ProjectDeployment{
		{}, {Mode: DeploymentModeHA, NodeID: LocalNodeID, Generation: 1},
		{Mode: DeploymentModeStandalone, NodeID: "remote", Generation: 1},
		{Mode: DeploymentModeStandalone, NodeID: LocalNodeID, Generation: 2},
	} {
		if !errors.Is(d.ValidateLocal(), ErrDeploymentUnavailable) {
			t.Errorf("unsafe local routing for %+v", d)
		}
	}
	if data, err := json.Marshal(local); err != nil || string(data) != `{"mode":"standalone"}` {
		t.Fatalf("unexpected public deployment %s: %v", data, err)
	}
}
