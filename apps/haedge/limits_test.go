package main

import (
	"testing"
	"time"
)

func TestEdgeOptions(t *testing.T) {
	values := map[string]string{}
	get := func(name string) string { return values[name] }
	l, err := edgeLimits(get)
	if err != nil || l.MaxInflight != 0 || l.MaxQueue != 0 {
		t.Fatal("unexpected defaults")
	}
	values["HA_EDGE_MAX_QUEUE"] = "5"
	values["HA_EDGE_QUEUE_TIMEOUT_MS"] = "100"
	if _, err := edgeLimits(get); err == nil {
		t.Fatal("queue without limits")
	}
	values["HA_EDGE_MAX_PER_SEAT"] = "3"
	values["HA_EDGE_MAX_INFLIGHT"] = "8"
	values["HA_EDGE_PROBE_SERVICES"] = "auth,storage"
	l, err = edgeLimits(get)
	if err != nil || l.MaxInflight != 8 || l.MaxPerSeat != 3 || l.QueueTimeout != 100*time.Millisecond || l.MaxQueue != 5 || !l.ProbeAuth || !l.ProbeStorage {
		t.Fatal(l, err)
	}
	for key, value := range map[string]string{"HA_EDGE_MAX_INFLIGHT": "-1", "HA_EDGE_MAX_PER_SEAT": "∞", "HA_EDGE_QUEUE_TIMEOUT_MS": "0", "HA_EDGE_PROBE_SERVICES": "x", "HA_EDGE_MAX_QUEUE": "4294967296"} {
		old := values[key]
		values[key] = value
		if _, err := edgeLimits(get); err == nil {
			t.Fatal("invalid option", key)
		}
		values[key] = old
	}
}

func TestProjectLimits(t *testing.T) {
	values := map[string]string{"HA_EDGE_PROJECT_MAX_INFLIGHT": "19", "HA_EDGE_PROJECT_MAX_PER_SEAT": "6", "HA_EDGE_PROJECT_MAX_RPS": "11", "HA_EDGE_MAX_QUEUE": "3", "HA_EDGE_QUEUE_TIMEOUT_MS": "1"}
	get := func(k string) string { return values[k] }
	if _, err := edgeLimits(get); err == nil {
		t.Fatal("missing topology")
	}
	for slot, want := range map[string][3]int{"first": {10, 3, 6}, "second": {9, 3, 5}, "single": {19, 6, 11}} {
		values["HA_EDGE_PROJECT_SLOT"] = slot
		got, err := edgeLimits(get)
		if err != nil || [3]int{got.MaxInflight, got.MaxPerSeat, got.MaxRPS} != want {
			t.Fatal(slot, got, err)
		}
	}
	values["HA_EDGE_PROJECT_SLOT"] = "first"
	values["HA_EDGE_MAX_INFLIGHT"] = "8"
	values["HA_EDGE_MAX_PER_SEAT"] = "8"
	got, err := edgeLimits(get)
	if err != nil || got.MaxInflight != 8 || got.MaxPerSeat != 3 {
		t.Fatal(got, err)
	}
	for k, v := range map[string]string{"HA_EDGE_PROJECT_MAX_RPS": "1000001", "HA_EDGE_PROJECT_MAX_INFLIGHT": "1", "HA_EDGE_PROJECT_MAX_PER_SEAT": "1", "HA_EDGE_PROJECT_SLOT": "third"} {
		old := values[k]
		values[k] = v
		if _, err := edgeLimits(get); err == nil {
			t.Fatal(k, v)
		}
		values[k] = old
	}
}
