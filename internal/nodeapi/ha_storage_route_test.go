package nodeapi

import (
	"net/netip"
	"testing"
)

func TestStorageRoute(t *testing.T) {
	sql := netip.MustParseAddrPort("10.0.0.1:8003")
	good := "9443,10.0.0.2:443,10.0.0.3,100"
	r, e := parseStorageRoute(good, sql, 8004)
	if e != nil || r.listen.String() != "10.0.0.1:9443" || r.limit != 100 || r.source.String() != "10.0.0.3" || r.upstream.String() != "10.0.0.2:443" {
		t.Fatal(e)
	}
	for _, v := range []string{"", good + ",", "8003,10.0.0.2:443,10.0.0.3,100", "8004,10.0.0.2:443,10.0.0.3,100", "9443,10.0.0.1:443,10.0.0.3,100", "9443,10.0.0.2:5432,10.0.0.3,100", "9443,10.0.0.2:443,10.0.0.2,100", "9443,10.0.0.2:443,0.0.0.0,100", "9443,10.0.0.2:443,10.0.0.3,0", "9443,8.8.8.8:443,10.0.0.3,100"} {
		if _, e := parseStorageRoute(v, sql, 8004); e == nil {
			t.Fatal(v)
		}
	}
}

func TestSingletonRoutes(t *testing.T) {
	sql := netip.MustParseAddrPort("10.0.0.1:8003")
	gates := [3]netip.AddrPort{netip.MustParseAddrPort("10.0.0.5:8003"), sql, netip.MustParseAddrPort("10.0.0.6:8003")}
	pin := func() *writerPin {
		store, _ := parseStorageRoute("9443,10.0.0.2:443,10.0.0.3,100", sql, 8004)
		p := &writerPin{address: sql, limit: 16, relays: []storageRoute{*store}}
		p.cfg.GrantPort = 8004
		p.target.Seat = "B"
		p.target.Address = netip.MustParseAddrPort("10.0.0.4:5432")
		return p
	}
	good := "10.1.1.1,10.1.1.2,10.1.1.3,"
	p := pin()
	if p.reserveTasks(good+"8444,8445,4", gates) != nil || len(p.excluded) != 3 || p.limit != 12 || p.relays[0].limit != 96 || p.relays[1].upstream != p.target.Address || p.relays[2].upstream != p.relays[0].upstream || !p.occupied(netip.MustParseAddrPort("10.0.0.1:8445")) {
		t.Fatal("incorrect reserve")
	}
	for _, r := range p.relays[1:] {
		if r.source.String() != "10.1.1.2" || r.limit != 4 {
			t.Fatal(r)
		}
	}
	for _, v := range []string{good + "8444,8444,4", good + "8004,8444,4", good + "9443,8444,4", good + "8444,8445,16", "10.1.1.2,10.1.1.2,10.1.1.3,8444,8445,4", "10.0.0.5,10.1.1.2,10.1.1.3,8444,8445,4"} {
		if pin().reserveTasks(v, gates) == nil {
			t.Fatal(v)
		}
	}
}
