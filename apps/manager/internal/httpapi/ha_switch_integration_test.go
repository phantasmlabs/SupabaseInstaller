//go:build integration

package httpapi

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func checkLiveSwitch(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), p contracts.HAPrimary, rows []contracts.HAStandby, target string, faults *stageFaults, writers []contracts.HAWriter) {
	t.Helper()
	base := "/api/ha/primaries/" + p.ID
	loseAck := func(dest string) {
		heartbeat()
		faults.loseSwitch.Store(true)
		c.request(t, "POST", base+"/switch/"+dest, nil, 503, "HA_SWITCH_PENDING")
		if faults.loseSwitch.Load() {
			t.Fatal("missing switch fault")
		}
		c.handler = reopen()
		heartbeat()
		c.request(t, "POST", base+"/writer", nil, 409, "HA_SWITCH_CONFLICT")
		c.request(t, "DELETE", "/api/ha/standbys/"+rows[0].ID, nil, 409, "HA_STANDBY_CONFLICT")
	}
	if target == "C" {
		// Drop C's enable acknowledgement before the first handoff.
		loseAck("C")
		cancelled := bootstrapReply[contracts.HASwitch](t, c.request(t, "POST", base+"/switch/A", nil, 200, ""))
		if cancelled.State != "closed" || cancelled.Leader != "A" {
			t.Fatal("could not cancel pending switch")
		}
		t.Log("Cancelled after losing the candidate acknowledgement")
	}
	for _, seat := range []string{target, "A"} {
		if target == "C" && seat == "A" {
			// C will already have relinquished leadership before its disable reply is lost.
			loseAck("A")
			c.request(t, "POST", base+"/switch/C", nil, 503, "HA_SWITCH_PENDING")
			t.Log("Rejected cancellation after the new writer took over")
		}
		heartbeat()
		t.Log("Planned switch to", seat)
		v := bootstrapReply[contracts.HASwitch](t, c.request(t, "POST", base+"/switch/"+seat, nil, 200, ""))
		if v.PrimaryID != p.ID || v.SystemID != p.SystemID || v.Leader != seat || v.Target != seat || seat == "A" && v.State != "closed" || seat != "A" && v.State != "active" {
			t.Fatal("switch state mismatch", v.State)
		}
		c.handler = reopen()
		heartbeat()
		if seat != "A" {
			for _, row := range rows {
				c.request(t, "DELETE", "/api/ha/standbys/"+row.ID, nil, 409, "HA_STANDBY_CONFLICT")
			}
			got := bootstrapReply[contracts.HASwitch](t, c.request(t, "POST", base+"/switch/verify", nil, 200, ""))
			if got.ID != v.ID || got.Leader != seat {
				t.Fatal("lost writer on Manager restart")
			}
		}
		heartbeat()
		observed := bootstrapReply[struct {
			PrimaryID, ServerID, SystemID, Seat, Host string
			Port                                      int
		}](t, c.request(t, "POST", base+"/writer", nil, 200, ""))
		if observed.PrimaryID != p.ID || observed.ServerID != p.ServerID || observed.SystemID != p.SystemID || observed.Seat != seat || observed.Host != "pg-"+strings.ToLower(seat) || observed.Port != 5432 {
			t.Fatal("invalid observed writer")
		}
		writer := strings.TrimPrefix(observed.Host, "pg-")
		probe := func(member string) {
			if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-"+member, "python3", "-c", replicationTest, member, v.ID+"-"+writer, writer); err != nil {
				t.Fatal("post-switch WAL mismatch", member)
			}
		}
		probe(writer)
		for _, member := range []string{"a", "b", "c"} {
			if member != writer {
				probe(member)
			}
		}
		checkLiveWriters(t, c, heartbeat, p, writers, writer, v.ID+"-"+writer)
		if os.Getenv("HA_APP_TEST") == "1" {
			verifyLiveApps(t, c, heartbeat, p, v.ID+"-"+writer)
		}
		t.Log("Verified new writes and both replicas after switch to", seat)
	}
}
