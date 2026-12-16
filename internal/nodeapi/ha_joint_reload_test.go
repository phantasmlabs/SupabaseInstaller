package nodeapi

import (
	"net/netip"
	"testing"
)

func TestJointReloadRejectsUnboundEndpoints(t *testing.T) {
	addr := netip.MustParseAddrPort
	sql := addr("127.0.0.1:5432")
	j := jointReload{Client: addr("127.0.0.1:2379"), Peer: addr("127.0.0.1:2380"), Patroni: addr("127.0.0.1:8008"), Cluster: 17, Member: 3, SystemID: "1234567890123456789", Role: "primary"}
	if !j.valid(sql) {
		t.Fatal("valid local enrollment")
	}
	for _, bad := range []netip.AddrPort{addr("10.0.0.1:2379"), addr("127.0.0.1:0"), sql, j.Peer, j.Patroni} {
		changed := j
		changed.Client = bad
		if changed.valid(sql) {
			t.Fatal("invalid local enrollment")
		}
	}
	j.Role = "unknown"
	if j.valid(sql) {
		t.Fatal("missing role")
	}
}

func TestJointReloadVoters(t *testing.T) {
	j := jointReload{Member: 1, Voters: []voterPin{{"B", netip.MustParseAddrPort("10.0.0.2:2379"), 2}, {"C", netip.MustParseAddrPort("10.0.0.3:2379"), 3}}}
	pins, err := j.voters("A")
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"header":{"cluster_id":"8","member_id":"2","revision":"7"},"members":[{"ID":"1","name":"dcs-a"},{"ID":"2","name":"dcs-b"},{"ID":"3","name":"dcs-c"}]}`)
	if !validVoter(data, 8, 2, pins, true) || validVoter(data, 8, 3, pins, true) || validVoter(data, 9, 2, pins, true) {
		t.Fatal("voter identity")
	}
	j.Voters[1].ID = 2
	if _, err := j.voters("A"); err == nil {
		t.Fatal("duplicate voter")
	}
	pins[3] = "dcs-a"
	if validVoter(data, 8, 2, pins, true) {
		t.Fatal("wrong third member")
	}
}
