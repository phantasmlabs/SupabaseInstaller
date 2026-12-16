package haconfig

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIndependentThreeMemberTopology(t *testing.T) {
	seats := [3]Placement{{"a", 8200}, {"b", 0}, {"c", 8200}}
	for _, policy := range []string{"async", "strict_sync"} {
		for _, restore := range []bool{false, true} {
			plan, err := Render("sbi-ha-example", policy, 360, restore, seats)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(plan)
			if err != nil || strings.Contains(string(data), "password") || strings.Contains(string(data), "authentication") {
				t.Fatal("unsafe preview")
			}
			unique := map[string]bool{}
			for i, member := range plan.Members {
				for _, volume := range []string{member.DataVolume, member.ConfigVolume, member.EtcdVolume} {
					if !strings.HasPrefix(volume, plan.Scope+"-") || unique[volume] {
						t.Fatal("shared or unscoped volume")
					}
					unique[volume] = true
				}
				if member.WriterPort != seats[i].WriterPort || member.NodeID != seats[i].NodeID || member.Patroni["scope"] != plan.Scope {
					t.Fatal("incorrect placement")
				}
				init := "standby_clone"
				if i == 0 {
					init = "bootstrap"
					if restore {
						init = "restore"
					}
				}
				if member.Initialization != init {
					t.Fatal("unexpected initialization mode")
				}
				pg := member.Patroni["postgresql"].(map[string]any)
				dcs := member.Patroni["bootstrap"].(map[string]any)["dcs"].(map[string]any)
				if pg["parameters"].(map[string]any)["max_connections"] != 360 || dcs["synchronous_mode"] != (policy == "strict_sync") || dcs["check_timeline"] != true {
					t.Fatal("plan drift")
				}
				if policy == "strict_sync" && (dcs["synchronous_mode_strict"] != true || dcs["primary_stop_timeout"] != 3) {
					t.Fatal("strict policy incomplete")
				}
			}
		}
	}
}
func TestInvalidTopology(t *testing.T) {
	seats := [3]Placement{{"a", 8200}, {"b", 0}, {"c", 8200}}
	for _, name := range []string{"", "../data", "a;echo", "A", "scope network"} {
		if _, err := Render(name, "async", 250, false, seats); err == nil {
			t.Fatal(name)
		}
	}
	for _, m := range []Placement{{"local", 8200}, {"b", 8200}, {"c", 0}, {"c", 65536}} {
		seats[2] = m
		if _, err := Render("cluster", "async", 250, false, seats); err == nil {
			t.Fatal("accepted bad writer")
		}
	}
}
