package hawriter

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func gatedRequest(t *testing.T) contracts.HAWriterRequest {
	t.Helper()
	q := request(t)
	w := &q.DCS.Workspace
	w.Placements[2].WriterPort = 6202
	files, e := w.Files()
	if e != nil {
		t.Fatal(e)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	return q
}
func TestGatedRoutes(t *testing.T) {
	q := gatedRequest(t)
	r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("e", 64)}
	direct, e := r.member(q)
	if e != nil {
		t.Fatal(e)
	}
	r.Gates = [3]netip.AddrPort{
		netip.MustParseAddrPort("10.2.3.1:6200"), netip.MustParseAddrPort("10.2.3.2:6201"), netip.MustParseAddrPort("10.2.3.3:6202")}
	m, e := r.member(q)
	if e != nil || m.label == direct.label || len(m.mounts) != 0 {
		t.Fatal("route identity", e)
	}
	cfg := m.args[len(m.args)-1]
	for _, want := range []string{`"address":"10.2.3.1","port_value":6200`, `"address":"10.2.3.2","port_value":6201`, `"address":"10.2.3.3","port_value":6202`, `"send":{"text":"0000000804d2162f"}`, `"receive":[{"text":"53"}]`, `"type":"STATIC"`, `"healthy_panic_threshold":{"value":0}`, `"close_connections_on_host_health_failure":true`} {
		if !strings.Contains(cfg, want) {
			t.Fatal("missing", want)
		}
	}
	for _, bad := range []string{"/primary", "8008", "STRICT_DNS", `"address":"pg-`, caPath} {
		if strings.Contains(cfg, bad) {
			t.Fatal("direct route", bad)
		}
	}
	q.Action, q.Leader = "check", "C"
	checked, e := r.member(q)
	if e != nil || !slices.Equal(m.create(), checked.create()) {
		t.Fatal("unexpected route mutation", e)
	}
	q.Action, q.Leader, q.DCS.Action = "stop", "", "stop"
	stopped, e := r.member(q)
	if e != nil || stopped.label != m.label {
		t.Fatal("cleanup identity", e)
	}
	for _, s := range []string{"127.0.0.1:6202", "8.8.8.8:6202", "[fd00::c]:6202", "10.2.3.1:6202", "10.2.3.3:6100", "10.2.3.3:5432", ""} {
		bad := r
		bad.Gates[2], _ = netip.ParseAddrPort(s)
		if _, e := bad.member(q); e == nil {
			t.Fatal("accepted", s)
		}
	}
	r.Gates[2] = netip.MustParseAddrPort("10.2.3.4:6202")
	changed, e := r.member(q)
	if e != nil || changed.label == m.label {
		t.Fatal("different deployment reused owner")
	}
}
