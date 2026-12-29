package hapgprimary

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestLocalRejoinPatroniLock(t *testing.T) {
	q := sample(t)
	cfg, err := lockedSeatConfig(q)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if json.Unmarshal(cfg, &m) != nil {
		t.Fatal("config")
	}
	tags := m["tags"].(map[string]any)
	pg := m["postgresql"].(map[string]any)
	if tags["nofailover"] != true || tags["noloadbalance"] != true || pg["pre_promote"] != "/bin/false" || pg["remove_data_directory_on_rewind_failure"] != false || pg["remove_data_directory_on_diverged_timelines"] != false || m["name"] != "pg-a" {
		t.Fatal("unlocked replica")
	}
	q.Password = ""
	if _, err = lockedSeatConfig(q); err == nil {
		t.Fatal("accepted missing password")
	}
	for _, script := range []string{seatStart + startScript, seatLoad, seatExport} {
		if err := exec.Command("/bin/bash", "-n", "-c", script).Run(); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(seatStart, "-data-a") || strings.Contains(seatStart, "-config-a") {
		t.Fatal("original volume reused")
	}
}

func TestLocalRejoinMemberKey(t *testing.T) {
	s := localSeat{revision: 20}
	if !s.check(dcsRead{}, false) {
		t.Fatal("absent")
	}
	kv := dcsKV{Created: 21, Lease: 33, Value: []byte(`{"role":"replica","tags":{"nofailover":true,"noloadbalance":true}}`)}
	row := dcsRead{Count: 1, KVs: []dcsKV{kv}}
	if s.check(row, false) || !s.check(row, true) || !s.check(row, true) {
		t.Fatal("member")
	}
	for _, fault := range []string{"old", "lease", "role", "election", "load", "absent", "recreated"} {
		bad := dcsRead{Count: 1, KVs: []dcsKV{kv}}
		switch fault {
		case "old":
			bad.KVs[0].Created--
		case "lease":
			bad.KVs[0].Lease++
		case "role":
			bad.KVs[0].Value = []byte(strings.Replace(string(kv.Value), "replica", "leader", 1))
		case "election":
			bad.KVs[0].Value = []byte(strings.Replace(string(kv.Value), "nofailover", "missing", 1))
		case "load":
			bad.KVs[0].Value = []byte(strings.Replace(string(kv.Value), "noloadbalance", "missing", 1))
		case "absent":
			bad = dcsRead{}
		case "recreated":
			bad.KVs[0].Created++
		}
		if s.check(bad, true) {
			t.Fatal(fault)
		}
	}
}
