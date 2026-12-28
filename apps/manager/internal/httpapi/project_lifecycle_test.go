package httpapi

import (
	"strings"
	"testing"
)

func TestClusterLifecycleAllowlist(t *testing.T) {
	token := strings.Repeat("a", 64)
	for _, body := range []string{
		`{"action":"lifecyclePlan","operation":"realtimeInspect"}`,
		`{"action":"lifecyclePlan","operation":"envoyConfigure","envoyTotal":410,"envoyIdle":160}`,
		`{"action":"lifecycleApply","operation":"envoyConfigure","approval":"` + token + `","adminPassword":"test"}`,
		`{"action":"lifecyclePlan","operation":"services"}`,
		`{"action":"lifecycleApply","operation":"rollback","approval":"` + token + `"}`,
		`{"action":"lifecyclePlan","operation":"stop"}`,
		`{"action":"lifecycleApply","operation":"delete","approval":"` + token + `","confirmation":"shop"}`,
		`{"action":"lifecycleApply","operation":"clean","approval":"` + token + `"}`,
	} {
		if !readJoinRequest(strings.NewReader(body), new(joinRequest)) {
			t.Fatal(body)
		}
	}
	for _, body := range []string{
		`{"action":"lifecyclePlan","operation":"envoyConfigure"}`,
		`{"action":"lifecyclePlan","operation":"envoyConfigure","envoyTotal":410,"envoyIdle":411}`,
		`{"action":"lifecyclePlan","operation":"envoyConfigure","envoyTotal":409,"envoyIdle":160}`,
		`{"action":"lifecyclePlan","operation":"envoyConfigure","envoyTotal":500,"envoyIdle":159}`,
		`{"action":"lifecyclePlan","operation":"envoyConfigure","envoyTotal":3601,"envoyIdle":500}`,
		`{"action":"lifecyclePlan","operation":"envoySwitch","envoyTotal":500,"envoyIdle":180}`,
		`{"action":"lifecyclePlan","operation":"realtimePair","host":"10.0.0.1"}`,
		`{"action":"lifecyclePlan","operation":"realtimeRecover","command":"run"}`,
		`{"action":"lifecycleApply","operation":"realtimeInspect","approval":"` + token + `"}`,
		`{"action":"lifecycleApply","operation":"envoyInspect","approval":"` + token + `"}`,
		`{"action":"lifecycleApply","operation":"envoyConfigure","envoyTotal":600,"envoyIdle":200,"approval":"` + token + `"}`,
		`{"action":"lifecyclePlan","operation":"services","image":"other"}`,
		`{"action":"lifecyclePlan","operation":"services","controlProtocol":1}`,
		`{"action":"lifecycleApply","operation":"restart","approval":"` + token + `","controlRelease":"` + token + `"}`,
		`{"action":"lifecycleApply","operation":"rollback"}`,
		`{"action":"lifecyclePlan","operation":"shell"}`,
		`{"action":"lifecyclePlan","operation":"stop","operation":"start"}`,
		`{"action":"lifecyclePlan","operation":"update","image":"other"}`,
		`{"action":"lifecycleApply","operation":"delete","approval":"` + token + `"}`,
		`{"action":"lifecycleApply","operation":"stop","approval":"short"}`,
		`{"action":"lifecycleApply","operation":"clean","approval":"` + token + `","namespace":"other"}`,
	} {
		if readJoinRequest(strings.NewReader(body), new(joinRequest)) {
			t.Fatal(body)
		}
	}
}

func TestManagedReleaseReview(t *testing.T) {
	req := joinRequest{Action: "lifecyclePlan", Operation: "realtimeInspect"}
	r := &runtimeReview{Phase: "paired", Members: []string{"a.lab", "b.lab"}, Registered: true}
	result := lifecycleResult{Review: r}
	if !result.validReview(req) {
		t.Fatal("safe member review rejected")
	}
	for _, bad := range [][]string{{"a", "a"}, {"a", "peer..domain"}, {"a", "b", "c"}, {"user@host"}, {"A"}} {
		r.Members = bad
		if result.validReview(req) {
			t.Fatal("invalid membership", bad)
		}
	}
	req.Operation = "envoySwitch"
	result.Count = 1
	result.Review = &runtimeReview{Phase: "staged", Active: "nginx", Candidate: strings.Repeat("e", 64), TotalSeconds: 410, IdleSeconds: 160}
	if !result.validReview(req) {
		t.Fatal("safe gateway review rejected")
	}
	result.Review.Candidate = "unreviewed-config"
	if result.validReview(req) {
		t.Fatal("invalid revision")
	}
	result.Review.Candidate = ""
	result.Review.Members = []string{"node"}
	if result.validReview(req) {
		t.Fatal("different operation payload")
	}
	for _, op := range []string{"envoyStage", "envoyConfigure", "envoySwitch", "envoyRollback", "envoyRestore",
		"realtimeRegister", "realtimePair", "realtimeMaintenance", "realtimeResume", "realtimeRenew",
		"realtimeRepair", "realtimeRecover", "realtimeSingle"} {
		if !managedOperation(op) || !requiresRuntimeConfirmation(op) {
			t.Fatal(op)
		}
	}
}
