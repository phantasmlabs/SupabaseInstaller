package httpapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestElasticHATargetBinding(t *testing.T) {
	target := func(role, host, fp string) string {
		return `{"role":"` + role + `","host":"` + host + `","port":22,"user":"root","fingerprint":"SHA256:` + strings.Repeat(fp, 43) + `","privateKey":"-----BEGIN PRIVATE KEY-----` + strings.Repeat("k", 64) + `"}`
	}
	mixed, witness := target("mixed", "10.0.0.2", "a"), target("witness", "10.0.0.3", "b")
	targets := mixed + "," + witness
	preview := func(s string) string { return `{"action":"haPlan","targets":[` + s + `]}` }
	approval := strings.Repeat("a", 64)
	apply := `{"action":"haApply","approval":"` + approval + `","targets":[` + targets + `]}`
	for _, body := range []string{preview(targets), preview(witness), apply} {
		var req joinRequest
		if !readJoinRequest(strings.NewReader(body), &req) {
			t.Fatal("valid HA request rejected")
		}
		data, err := json.Marshal(req)
		if err != nil || !strings.Contains(string(data), witness) {
			t.Fatal("target credential missing from executor request")
		}
	}
	for _, bad := range []string{preview(""), preview(mixed), preview(witness + "," + mixed), preview(targets + "," + witness), preview(strings.Replace(targets, "10.0.0.3", "10.0.0.2", 1)), preview(strings.Replace(targets, "10.0.0.3", "8.8.8.8", 1)), preview(strings.Replace(targets, strings.Repeat("b", 43), strings.Repeat("a", 43), 1)), preview(strings.Replace(targets, `"port":`, `"port":22,"port":`, 1)), preview(strings.Replace(targets, `"role":`, `"provider":"ssh","role":`, 1)), strings.Replace(apply, "haApply", "haPlan", 1), strings.Replace(apply, approval, "old", 1)} {
		if readJoinRequest(strings.NewReader(bad), new(joinRequest)) {
			t.Fatal("unsafe HA request accepted")
		}
	}
	var response joinState
	if err := json.Unmarshal([]byte(`{"haPlan":{"targets":[`+targets+`]}}`), &response); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(response)
	if err != nil || strings.Contains(string(data), "privateKey") || strings.Contains(string(data), "PRIVATE KEY") {
		t.Fatal("credential leaked through plan")
	}
}

func TestJoinStateObservedWorkloads(t *testing.T) {
	var state joinState
	err := json.Unmarshal([]byte(`{"nodes":[{"role":"mixed","workloads":[{"role":"pgbouncer","running":1,"ready":0,"credentials":"secret"}]},{"workloads":[]},{}]}`), &state)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(state)
	if err != nil || !strings.Contains(string(data), `"workloads":[{"role":"pgbouncer","running":1,"ready":0}]`) ||
		!strings.Contains(string(data), `"workloads":[]`) || strings.Count(string(data), `"workloads"`) != 2 || strings.Contains(string(data), "secret") {
		t.Fatalf("lost workload health or returned unexpected fields: %s", data)
	}
}
