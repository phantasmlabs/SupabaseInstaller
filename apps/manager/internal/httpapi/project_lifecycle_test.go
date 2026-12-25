package httpapi

import (
	"strings"
	"testing"
)

func TestClusterLifecycleAllowlist(t *testing.T) {
	token := strings.Repeat("a", 64)
	for _, body := range []string{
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
		`{"action":"lifecyclePlan","operation":"services","image":"other"}`,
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
