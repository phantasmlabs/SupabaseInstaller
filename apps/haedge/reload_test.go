package main

import (
	"os"
	"testing"
	"time"
)

func TestAdmissionSnapshot(t *testing.T) {
	path := admissionPath(t.TempDir(), "server")
	get := func(k string) string {
		return map[string]string{"HA_EDGE_PROJECT_SLOT": "second", "HA_EDGE_PROJECT_MAX_INFLIGHT": "9", "HA_EDGE_PROJECT_MAX_RPS": "10", "HA_EDGE_MAX_PER_SEAT": "2"}[k]
	}
	if l, err := admissionSnapshot(path, true, get); err != nil || l.MaxPerSeat != 2 {
		t.Fatal(l, err)
	}
	if _, err := admissionSnapshot(path, false, get); err == nil {
		t.Fatal("missing policy during reload")
	}
	const valid = `{"maxInflight":20,"maxPerSeat":3,"maxQueue":6,"queueTimeoutMs":500}`
	for _, raw := range []string{`{}`, `{"maxInflight":0,"maxPerSeat":0,"maxQueue":2,"queueTimeoutMs":0}`, valid[:len(valid)-1] + `,"maxInflight":5}`, valid[:len(valid)-1] + `,"maxRPS":12}`, valid} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		l, err := admissionSnapshot(path, false, get)
		if raw == valid {
			if err != nil || l.MaxInflight != 4 || l.MaxPerSeat != 3 || l.MaxQueue != 6 || l.MaxRPS != 5 || l.QueueTimeout != 500*time.Millisecond {
				t.Fatal(l, err)
			}
		} else if err == nil {
			t.Fatal("accepted invalid snapshot", raw)
		}
	}
}
