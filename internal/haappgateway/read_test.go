package haappgateway

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
)

func TestReadRoutingOptIn(t *testing.T) {
	apps := placements()
	raw, err := RenderWithReaders(apps)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(apps)
	again, err := RenderWithReaders(apps)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatal("unstable reader order")
	}
	off, err := Render(apps)
	if err != nil || bytes.Contains(off, []byte("rest-ro")) || bytes.Contains(off, []byte("retry_policy")) {
		t.Fatal("non-opt-in route changed")
	}
	var root object
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	clusters := root["static_resources"].(object)["clusters"].([]any)
	ro := clusters[len(clusters)-1].(object)
	priorities := ro["load_assignment"].(object)["endpoints"].([]any)
	if ro["name"] != "rest-ro" || len(priorities) != 2 || len(priorities[0].(object)["lb_endpoints"].([]any)) != 2 || len(priorities[1].(object)["lb_endpoints"].([]any)) != 3 || priorities[1].(object)["priority"] != float64(1) {
		t.Fatal("expected one reader per seat and all writers in reserve")
	}
	for _, v := range []string{"rest-ro-a-1", "rest-ro-c-1", "/rpc/sbi_replica_health", "x-sbi-read-consistency", "eventual", "GET|HEAD", "previous_priorities"} {
		if !bytes.Contains(raw, []byte(v)) {
			t.Fatalf("missing %q", v)
		}
	}
	if bytes.Count(raw, []byte("retry_policy")) != 1 || bytes.Index(raw, []byte("x-sbi-read-consistency")) > bytes.Index(raw, []byte(`"prefix":"/rest/v1/"`)) {
		t.Fatal("expected only a scoped safe read retry before generic REST")
	}
}
