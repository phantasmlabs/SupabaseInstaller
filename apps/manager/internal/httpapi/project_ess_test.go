package httpapi

import (
	"strings"
	"testing"
)

func TestESSProjectCommands(t *testing.T) {
	plan := `{"action":"essPlan","enabled":false,"template":"default","maxWorkers":1,"budgetCents":42408,"upWindows":2,"downWindows":3,"cooldown":0}`
	for _, body := range []string{plan, strings.Replace(plan, "default", "ecs.u1-c1m2.large", 1), `{"action":"essStatus"}`, `{"action":"essApply","approval":"` + strings.Repeat("a", 64) + `"}`} {
		if !readJoinRequest(strings.NewReader(body), &joinRequest{}) {
			t.Fatal(body)
		}
	}
	for _, body := range []string{strings.Replace(plan, "default", "unbound", 1), strings.Replace(plan, "false", "null", 1), strings.Replace(plan, "essPlan", "scalingPlan", 1), strings.Replace(plan, "3,", "121,", 1), plan[:len(plan)-1] + `,"enabled":true}`, `{"action":"essApply","approval":"invalid"}`, `{"action":"essStatus","project":"other"}`} {
		if readJoinRequest(strings.NewReader(body), &joinRequest{}) {
			t.Fatal(body)
		}
	}
}
