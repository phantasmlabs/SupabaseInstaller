//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agent "supabase-manager/apps/provisioner/integration"
	"supabase-manager/internal/contracts"
)

func checkLiveDCS(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), s contracts.HAServer, agents [3]*agent.Agent, image string, faults *stageFaults) {
	t.Helper()
	t.Setenv("NODE_HA_ETCD_IMAGE", image)
	net, err := fixtureDocker("network", "create", "--internal", s.Scope)
	if err != nil {
		t.Fatal("create isolated DCS network")
	}
	defer func() {
		if _, err := fixtureDocker("network", "rm", strings.TrimSpace(string(net))); err != nil {
			t.Error("remove test network")
		}
	}()
	defer func() {
		// An unresolved switch deliberately prevents Manager cleanup. Only clean
		// fixture-owned members attached to this newly allocated network.
		if t.Failed() {
			for _, role := range []string{"gateway", "app", "writer", "standby", "primary", "dcs"} {
				ids, err := fixtureDocker("container", "ls", "-aq", "--no-trunc", "--filter", "network="+strings.TrimSpace(string(net)), "--filter", "name=^/"+s.Scope+"-", "--filter", "label=io.supabase-manager.ha."+role)
				if err != nil {
					t.Error("fixture inventory failed")
					continue
				}
				for _, id := range strings.Fields(string(ids)) {
					if _, err := fixtureDocker("stop", "--timeout", "8", id); err != nil {
						t.Error("stop test member")
						continue
					}
					if _, err := fixtureDocker("container", "rm", id); err != nil {
						t.Error("remove test member")
					}
				}
			}
		}
	}()
	defer func() {
		faults.blockCleanup.Store(false)
		if t.Failed() {
			rows := bootstrapReply[struct{ DCS []contracts.HADCS }](t, c.request(t, "GET", "/api/ha/dcs", nil, 200, "")).DCS
			for _, run := range rows {
				if run.ServerID == s.ID {
					c.request(t, "DELETE", "/api/ha/dcs/"+run.ID, nil, 204, "")
				}
			}
		}
	}() // Stop only operations owned by this temporary Manager.
	heartbeat()
	target := serverList + "/" + s.ID
	w := bootstrapReply[contracts.HAWorkspace](t, c.request(t, "POST", target+"/workspace", nil, 201, ""))
	trust := bootstrapReply[contracts.HATrust](t, c.request(t, "POST", target+"/trust", nil, 201, ""))
	var previous string
	var seed contracts.HASeed
	imageSeed := os.Getenv("HA_PG_SEED_IMAGE")
	t.Setenv("NODE_HA_SEED_IMAGE", imageSeed)
	primary := os.Getenv("HA_PG_PRIMARY_IMAGE")
	if primary != "" && imageSeed == "" {
		t.Fatal("primary requires seed image")
	}
	t.Setenv("NODE_HA_PRIMARY_IMAGE", primary)
	standby := os.Getenv("HA_PG_STANDBY_IMAGE")
	if standby != "" {
		if standby != primary {
			t.Fatal("standby test requires same Patroni image on all seats")
		}
		fixtureVolumes(t, s.Scope, "io.supabase-manager.ha.standby", []string{"-data-b", "-config-b", "-data-c", "-config-c"})
	}
	t.Setenv("NODE_HA_STANDBY_IMAGE", standby)
	t.Setenv("NODE_HA_WRITER_IMAGE", os.Getenv("HA_WRITER_IMAGE"))
	t.Setenv("NODE_HA_APPS", os.Getenv("HA_APP_TEST"))
	rounds := 2
	if os.Getenv("HA_SIGNING_ONLY") == "1" {
		if standby == "" {
			t.Fatal("signing fixture requires both standbys")
		}
		rounds = 1
	}
	for round := range rounds {
		if round == 1 && os.Getenv("HA_PG_SWITCH_TEST") != "1" {
			t.Setenv("NODE_HA_WRITER_IMAGE", "")
		}
		heartbeat()
		d := bootstrapReply[contracts.HADCS](t, c.request(t, "POST", target+"/dcs", nil, 201, ""))
		if d.ID == previous || d.State != "running" || d.WorkspaceID != w.ID || d.TrustID != trust.ID {
			t.Fatal("wrong DCS run")
		}
		previous = d.ID
		path := "/api/ha/dcs/" + d.ID
		c.handler = reopen()
		heartbeat()
		c.request(t, "POST", path+"/verify", nil, 200, "")
		if replay := bootstrapReply[contracts.HADCS](t, c.request(t, "POST", target+"/dcs", nil, 200, "")); replay != d {
			t.Fatal("start replay changed operation")
		}
		if imageSeed != "" {
			seed = checkSeed(t, c, reopen, heartbeat, s, d, faults, seed)
			if primary != "" {
				checkLivePrimary(t, c, reopen, heartbeat, seed, d, round, faults)
			}
			heartbeat()
		}
		if round == 0 && rounds > 1 {
			faults.blockCleanup.Store(true)
			c.request(t, "DELETE", path, nil, 503, "HA_DCS_CLEANUP_PENDING")
			faults.blockCleanup.Store(false)
			c.handler = reopen()
			heartbeat()
			active := bootstrapReply[struct{ DCS []contracts.HADCS }](t, c.request(t, "GET", "/api/ha/dcs", nil, 200, "")).DCS
			if len(active) != 1 || active[0].ID != d.ID || active[0].State != "stopping" || active[0].Members[0].State != "stopped" || active[0].Members[1].State != "stopped" || active[0].Members[2].State != "started" {
				t.Fatal("lost partial shutdown progress")
			}
		}
		c.request(t, "DELETE", path, nil, 204, "")
		c.request(t, "DELETE", path, nil, 204, "")
		for j, m := range w.Members {
			if info, err := os.Stat(filepath.Join(workspaceDir(agents[j], m, w.ID), "etcd", "member", "snap", "db")); err != nil || info.Size() == 0 {
				t.Fatal("missing persisted member")
			}
		}
	}
	c.request(t, "DELETE", "/api/ha/workspaces/"+w.ID, nil, 409, "HA_WORKSPACE_CHANGED")
	c.request(t, "DELETE", "/api/ha/trust/"+trust.ID, nil, 204, "")
}

// A disconnected Docker daemon must not leave test cleanup blocked forever.
// Cleanup may run after the request and test contexts have been cancelled.
func fixtureDocker(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "docker", args...).Output()
}
