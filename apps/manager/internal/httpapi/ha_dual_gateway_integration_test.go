//go:build integration

package httpapi

import (
	"net/http"
	"testing"

	"supabase-manager/internal/contracts"
)

func checkDualGateways(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), p contracts.HAPrimary) {
	root := serverList + "/" + p.ServerID
	heartbeat()
	batch := func() []contracts.HAApp {
		return bootstrapReply[struct {
			Apps []contracts.HAApp `json:"apps"`
		}](t, c.request(t, "POST", root+"/app-batches/AC", nil, 200, "")).Apps
	}
	apps := batch()
	if len(apps) != 2 || apps[0].Seat != "A" || apps[1].Seat != "C" || apps[0].State != "running" || apps[1].State != "running" {
		t.Fatal("missing application seat")
	}
	heartbeat()
	if again := batch(); len(again) != 2 || again[0] != apps[0] || again[1] != apps[1] {
		t.Fatal("batch retry replaced running seat")
	}
	start := func(seat string) contracts.HAGateway {
		heartbeat()
		g := bootstrapReply[contracts.HAGateway](t, c.request(t, "POST", root+"/gateways/"+seat, nil, 201, ""))
		if !g.PerSeat || g.PrimaryID != p.ID || g.Seat != seat || g.State != "running" || len(g.Apps) != 2 || g.Apps[0] != apps[0] || g.Apps[1] != apps[1] {
			t.Fatal("incorrect gateway identity", seat)
		}
		t.Log("Running gateway", seat)
		return g
	}
	a, b := start("A"), start("C")
	c.handler = reopen()
	heartbeat()
	if len(liveGateways(t, c)) != 2 || a.ID == b.ID {
		t.Fatal("lost second gateway after restart")
	}
	read := func(host string) {
		const probe = `
import json,sys,urllib.request
base='http://'+sys.argv[1]+':8080/'
assert json.load(urllib.request.urlopen(base+'rest/v1/ha_standby_fixture?id=eq.'+sys.argv[2],timeout=4))==[{'id':sys.argv[2]}]
assert urllib.request.urlopen(base+'functions/v1/health',timeout=4).read()==b'ok'
`
		if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-b", "python3", "-c", probe, host, p.ID); err != nil {
			t.Fatal("gateway read", host)
		}
	}
	read("managed-gateway-a")
	read("managed-gateway-c")
	if _, err := fixtureDocker("stop", "--time", "3", "sbi-ha-"+p.ServerID+"-managed-gateway-a"); err != nil {
		t.Fatal("stop isolated A gateway")
	}
	read("managed-gateway-c")
	read("managed-gateway")
	heartbeat()
	c.request(t, "POST", gatewayList+"/"+a.ID+"/verify", nil, 409, "HA_GATEWAY_CHANGED")
	heartbeat()
	c.request(t, "POST", gatewayList+"/"+b.ID+"/verify", nil, 200, "")
	t.Log("Gateway C survived A outage, both shared and independent routes answered")
	heartbeat()
	c.request(t, "DELETE", gatewayList+"/"+a.ID, nil, 204, "")
	for _, app := range apps {
		c.request(t, "DELETE", appList+"/"+app.ID, nil, 409, "HA_APP_CONFLICT")
	}
	next := start("A")
	if next.ID == a.ID {
		t.Fatal("reused gateway ID")
	}
	read("managed-gateway-a")
	read("managed-gateway-c")
	t.Log("Gateway A recovered without replacing C")
}
