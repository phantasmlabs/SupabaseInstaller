//go:build integration

package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

const appList = "/api/ha/apps"

func liveApps(t *testing.T, c *nodeHTTPClient) []contracts.HAApp {
	return bootstrapReply[struct{ Apps []contracts.HAApp }](t, c.request(t, "GET", appList, nil, 200, "")).Apps
}
func stopLiveApps(t *testing.T, c *nodeHTTPClient, heartbeat func(), p contracts.HAPrimary) {
	heartbeat()
	if os.Getenv("HA_GATEWAY_TEST") == "1" {
		for _, g := range liveGateways(t, c) {
			if g.PrimaryID == p.ID {
				for range 2 {
					c.request(t, "DELETE", gatewayList+"/"+g.ID, nil, 204, "")
				}
			}
		}
	}
	for _, a := range liveApps(t, c) {
		if a.PrimaryID == p.ID {
			c.request(t, "DELETE", appList+"/"+a.ID, nil, 204, "")
			c.request(t, "DELETE", appList+"/"+a.ID, nil, 204, "")
		}
	}
}
func startLiveApps(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), p contracts.HAPrimary, writers []contracts.HAWriter, seat string) {
	grantMarkerRead(t, p)
	if os.Getenv("HA_DUAL_GATEWAY_TEST") == "1" {
		checkDualGateways(t, c, reopen, heartbeat, p)
		return
	}
	heartbeat()
	t.Log("Starting managed app replicas on", seat)
	path := serverList + "/" + p.ServerID + "/apps/" + seat
	a := bootstrapReply[contracts.HAApp](t, c.request(t, "POST", path, nil, 201, ""))
	count := 1
	if seat == "C" && os.Getenv("HA_PG_SWITCH_TEST") != "1" {
		count = 2
	}
	if a.Seat != seat || a.PrimaryID != p.ID || a.Rest != count || a.Functions != count || a.State != "running" {
		t.Fatal("incorrect app placement")
	}
	c.handler = reopen()
	heartbeat()
	for _, w := range writers {
		c.request(t, "DELETE", writerList+"/"+w.ID, nil, 409, "HA_WRITER_CONFLICT")
	}
	if os.Getenv("HA_GATEWAY_TEST") == "1" {
		heartbeat()
		g := bootstrapReply[contracts.HAGateway](t, c.request(t, "POST", serverList+"/"+p.ServerID+"/gateways/"+seat, nil, 201, ""))
		if g.Seat != seat || g.PrimaryID != p.ID || len(g.Apps) != 1 || g.Apps[0] != a || g.State != "running" {
			t.Fatal("gateway creation mismatch")
		}
		c.handler = reopen()
		heartbeat()
		c.request(t, "DELETE", appList+"/"+a.ID, nil, 409, "HA_APP_CONFLICT")
		t.Log("Gateway pinned app after Manager restart")
	}
	verifyLiveApps(t, c, heartbeat, p, p.ID)
	heartbeat()
	result := bootstrapReply[struct {
		PrimaryID string          `json:"primaryId"`
		IDs       []string        `json:"appIds"`
		Config    json.RawMessage `json:"config"`
	}](t, c.request(t, "POST", "/api/ha/primaries/"+p.ID+"/app-gateway", nil, 200, ""))
	if result.PrimaryID != p.ID || len(result.IDs) != 1 || result.IDs[0] != a.ID {
		t.Fatal("gateway snapshot identity")
	}
	for i := 1; i <= count; i++ {
		for _, name := range []string{"rest", "functions"} {
			if !strings.Contains(string(result.Config), `"`+name+"-"+strings.ToLower(seat)+"-"+strconv.Itoa(i)+`"`) {
				t.Fatal("missing gateway target", name, i)
			}
		}
	}
}
func verifyLiveApps(t *testing.T, c *nodeHTTPClient, heartbeat func(), p contracts.HAPrimary, marker string) {
	heartbeat()
	rows := liveApps(t, c)
	if len(rows) != 1 || rows[0].PrimaryID != p.ID {
		t.Fatal("lost app operation")
	}
	a := rows[0]
	got := bootstrapReply[contracts.HAApp](t, c.request(t, "POST", appList+"/"+a.ID+"/verify", nil, 200, ""))
	if got != a {
		t.Fatal("app identity changed")
	}
	const probe = `
import urllib.request,json,sys
seat,key,count=sys.argv[1:]
def get(url):
    return urllib.request.urlopen(url,timeout=5).read()
for i in range(1,int(count)+1):
    assert json.loads(get('http://rest-'+seat+'-'+str(i)+':3000/ha_standby_fixture?id=eq.'+key))==[{'id':key}]
    assert get('http://functions-'+seat+'-'+str(i)+':9000/health')==b'ok'
`
	if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-b", "python3", "-c", probe, strings.ToLower(a.Seat), marker, strconv.Itoa(a.Rest)); err != nil {
		t.Fatal("private HTTP marker or function mismatch")
	}
	if os.Getenv("HA_GATEWAY_TEST") == "1" {
		heartbeat()
		list := liveGateways(t, c)
		if len(list) != 1 || list[0].PrimaryID != p.ID {
			t.Fatal("gateway not recovered")
		}
		g := bootstrapReply[contracts.HAGateway](t, c.request(t, "POST", gatewayList+"/"+list[0].ID+"/verify", nil, 200, ""))
		if g.ID != list[0].ID || len(g.Apps) != 1 || g.Apps[0] != a {
			t.Fatal("gateway verification mismatch")
		}
		const readGateway = `
import urllib.request,json,sys
base='http://managed-gateway:8080/'
assert json.load(urllib.request.urlopen(base+'rest/v1/ha_standby_fixture?id=eq.'+sys.argv[1],timeout=5))==[{'id':sys.argv[1]}]
assert urllib.request.urlopen(base+'functions/v1/health',timeout=5).read()==b'ok'
`
		if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-b", "python3", "-c", readGateway, marker); err != nil {
			t.Fatal("gateway HTTP data mismatch")
		}
		t.Log("Verified private gateway through both routes")
	}
	t.Log("Managed REST read current marker and Functions answered from", a.Seat)
}

const gatewayList = "/api/ha/gateways"

func liveGateways(t *testing.T, c *nodeHTTPClient) []contracts.HAGateway {
	return bootstrapReply[struct{ Gateways []contracts.HAGateway }](t, c.request(t, "GET", gatewayList, nil, 200, "")).Gateways
}

func grantMarkerRead(t *testing.T, p contracts.HAPrimary) {
	const grant = `
import json,psycopg2
password=json.load(open('/run/supabase-ha/patroni.json'))['postgresql']['authentication']['superuser']['password']
conn=psycopg2.connect(host='/var/run/postgresql',user='supabase_admin',password=password,dbname='postgres',connect_timeout=2,options='-c statement_timeout=6000')
with conn:
    with conn.cursor() as cur:
        cur.execute('grant select on public.ha_standby_fixture to anon')
`
	if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-a", "python3", "-c", grant); err != nil {
		t.Fatal("grant read on temporary marker table")
	}

}
