//go:build integration

package httpapi

import (
	"net/http"
	"os"
	"testing"

	"supabase-manager/internal/contracts"
)

func checkLivePrimary(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), seed contracts.HASeed, d contracts.HADCS, round int, faults *stageFaults) {
	t.Helper()
	heartbeat()
	target := serverList + "/" + seed.ServerID
	const list = "/api/ha/primaries"
	active := func() []contracts.HAPrimary {
		return bootstrapReply[struct{ Primaries []contracts.HAPrimary }](t, c.request(t, "GET", list, nil, 200, "")).Primaries
	}
	defer func() {
		if t.Failed() {
			heartbeat()
			for _, run := range active() {
				if run.ServerID == seed.ServerID {
					c.request(t, "DELETE", list+"/"+run.ID, nil, 204, "")
				}
			}
		}
	}()
	t.Log("Adopting offline seed under Patroni")
	p := bootstrapReply[contracts.HAPrimary](t, c.request(t, "POST", target+"/primary", nil, 201, ""))
	if p.State != "running" || p.ServerID != seed.ServerID || p.SystemID != seed.SystemID || p.SeedID != seed.ID || p.DCSID != d.ID || p.WorkspaceID != d.WorkspaceID {
		t.Fatal("wrong primary binding")
	}
	path := list + "/" + p.ID
	c.handler = reopen()
	heartbeat()
	if rows := active(); len(rows) != 1 || rows[0] != p {
		t.Fatal("lost active run after reopen")
	}
	c.request(t, "DELETE", "/api/ha/dcs/"+d.ID, nil, 409, "HA_DCS_CONFLICT")
	for _, url := range []string{path + "/verify", target + "/primary"} {
		if got := bootstrapReply[contracts.HAPrimary](t, c.request(t, "POST", url, nil, 200, "")); got != p {
			t.Fatal("primary replay changed run")
		}
	}
	if os.Getenv("HA_PG_STANDBY_IMAGE") != "" {
		checkLiveStandbys(t, c, reopen, heartbeat, p, round, faults)
	}
	c.request(t, "DELETE", path, nil, 204, "")
	c.request(t, "DELETE", path, nil, 204, "")
	if len(active()) != 0 {
		t.Fatal("primary still active")
	}
	heartbeat()
	if got := bootstrapReply[contracts.HASeed](t, c.request(t, "POST", target+"/seed/verify", nil, 200, "")); got != seed {
		t.Fatal("original volumes changed identity")
	}
	t.Log("Patroni stopped, original database verified offline")
}
