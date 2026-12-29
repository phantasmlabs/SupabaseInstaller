//go:build integration

package httpapi

import (
	"net/http"
	"os"
	"supabase-manager/internal/contracts"
	"testing"
)

// Write a distinct marker after both physical copies exist. A matching system
// ID alone would not distinguish current streaming from a stale base backup.
const replicationTest = `
import hashlib,json,sys,time,psycopg2
from pathlib import Path
seat, marker = sys.argv[1:3]
writer = sys.argv[3] if len(sys.argv)>3 else 'a'
auth = json.load(open('/run/supabase-ha/patroni.json'))['postgresql']['authentication']['superuser']
conn=psycopg2.connect(dbname='postgres',host='/var/run/postgresql',user=auth['username'],password=auth['password'],connect_timeout=2,options='-c statement_timeout=6000')
conn.autocommit=True
with conn.cursor() as c:
    # Patroni 4 resumes a single pause on its next HA cycle. Keep the
    # fault active across the Manager's quorum and leadership checks.
    flag = Path('/run/supabase-ha/fixture-paused')
    if marker == 'pause':
        try:
            end = time.monotonic()+25
            while time.monotonic()<end:
                c.execute("SELECT pg_wal_replay_pause() WHERE NOT pg_is_wal_replay_paused()")
                if not flag.exists(): flag.touch()
                if flag.stat().st_size: break
                time.sleep(.025)
        finally:
            c.execute("SELECT pg_wal_replay_resume() WHERE pg_is_wal_replay_paused()")
            flag.unlink(missing_ok=True)
        sys.exit(0)
    if marker in ('paused','resume'):
        if marker=='resume': flag.write_text('resume')
        for _ in range(80):
            c.execute("SELECT pg_is_wal_replay_paused(), EXISTS (SELECT FROM pg_stat_wal_receiver WHERE status='streaming')")
            if flag.exists()==(marker=='paused') and c.fetchone()==(marker=='paused',True):
                sys.exit(0)
            time.sleep(.05)
        sys.exit(1)
    if seat==writer:
        c.execute("select count(distinct application_name) from pg_stat_replication join pg_stat_ssl using(pid) where ssl and state='streaming' and application_name in ('pg-a','pg-b','pg-c')")
        assert c.fetchone()==(2,)
        c.execute('create table if not exists public.ha_standby_fixture(id text primary key)')
        c.execute('insert into public.ha_standby_fixture values (%s)', (marker,))
    else:
        for _ in range(35):
            c.execute("select pg_is_in_recovery(),to_regclass('public.ha_standby_fixture') is not null")
            if c.fetchone()==(True,True):
                c.execute('select 1 from public.ha_standby_fixture where id=%s',(marker,))
                if c.fetchone()==(1,): break
            time.sleep(.2)
        else: sys.exit(1)
print(hashlib.sha256(open('/etc/postgresql-custom/pgsodium_root.key','rb').read()).hexdigest())
`

func checkLiveStandbys(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), p contracts.HAPrimary, round int, faults *stageFaults) {
	t.Helper()
	const list = "/api/ha/standbys"
	active := func() []contracts.HAStandby {
		return bootstrapReply[struct{ Standbys []contracts.HAStandby }](t, c.request(t, "GET", list, nil, 200, "")).Standbys
	}
	defer func() {
		heartbeat()
		for _, v := range active() {
			if v.PrimaryID == p.ID {
				c.request(t, "DELETE", list+"/"+v.ID, nil, 204, "")
			}
		}
	}()
	for _, seat := range []string{"B", "C"} {
		heartbeat()
		t.Log("Starting standby", seat)
		url := serverList + "/" + p.ServerID + "/standbys/" + seat
		v := bootstrapReply[contracts.HAStandby](t, c.request(t, "POST", url, nil, 201, ""))
		if v.PrimaryID != p.ID || v.Seat != seat || v.SystemID != p.SystemID || v.State != "running" || v.SeedID != p.SeedID {
			t.Fatal("wrong standby identity")
		}
		heartbeat()
		if got := bootstrapReply[contracts.HAStandby](t, c.request(t, "POST", url, nil, 200, "")); got != v {
			t.Fatal("repeated start changed identity")
		}
	}
	c.handler = reopen()
	heartbeat()
	c.request(t, "DELETE", "/api/ha/primaries/"+p.ID, nil, 409, "HA_PRIMARY_CONFLICT")
	rows := active()
	if len(rows) != 2 {
		t.Fatal("lost standbys on restart")
	}
	for _, v := range rows {
		if got := bootstrapReply[contracts.HAStandby](t, c.request(t, "POST", list+"/"+v.ID+"/verify", nil, 200, "")); got != v {
			t.Fatal("standby check changed identity")
		}
	}
	var digest string
	for _, seat := range []string{"a", "b", "c"} {
		out, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-"+seat, "python3", "-c", replicationTest, seat, p.ID)
		if err != nil || len(out) != 65 || seat != "a" && string(out) != digest {
			t.Fatal("WAL replay or key mismatch at", seat)
		}
		digest = string(out)
	}
	t.Log("Both TLS streams replayed the committed marker and share the seed root")
	if os.Getenv("HA_SIGNING_ONLY") == "1" {
		checkLiveSigningUpgrade(t, p)
		if os.Getenv("HA_APP_TEST") == "1" {
			defer stopLiveWriters(t, c, heartbeat, p)
			writers := startLiveWriters(t, c, reopen, heartbeat, p, rows)
			defer stopLiveApps(t, c, heartbeat, p)
			startLiveApps(t, c, reopen, heartbeat, p, writers, "C")
		}
		return
	}
	for _, v := range rows {
		if v.Seat != "C" {
			continue
		}
		heartbeat()
		replay := func(action string) {
			if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-c", "python3", "-c", replicationTest, "c", action); err != nil {
				t.Fatal("could not change replay state", action)
			}
		}
		func() {
			if _, err := fixtureDocker("exec", "-d", "sbi-ha-"+p.ServerID+"-pg-c", "python3", "-c", replicationTest, "c", "pause"); err != nil {
				t.Fatal("could not start bounded pause")
			}
			replay("paused")
			defer replay("resume")
			c.request(t, "POST", list+"/"+v.ID+"/verify", nil, 409, "HA_STANDBY_CHANGED")
		}()
		c.request(t, "POST", list+"/"+v.ID+"/verify", nil, 200, "")
		t.Log("Detected paused replay with an active receiver, verified after resume")
	}
	func() {
		var writers []contracts.HAWriter
		if os.Getenv("HA_WRITER_IMAGE") != "" && os.Getenv("NODE_HA_WRITER_IMAGE") == "" {
			checkPrivateSQLRevoked(t, p)
		}
		if os.Getenv("NODE_HA_WRITER_IMAGE") != "" {
			defer stopLiveWriters(t, c, heartbeat, p)
			writers = startLiveWriters(t, c, reopen, heartbeat, p, rows)
			if os.Getenv("HA_APP_TEST") == "1" {
				stop := func() { stopLiveApps(t, c, heartbeat, p) }
				defer stop()
				if os.Getenv("HA_FUNCTION_TEST") == "1" {
					liveFunctionRollback(t, c, reopen, heartbeat, p, writers, stop)
				} else {
					startLiveApps(t, c, reopen, heartbeat, p, writers, []string{"C", "A"}[round])
				}
				if os.Getenv("HA_PG_SWITCH_TEST") != "1" {
					stop()
				}
			}
			if os.Getenv("HA_PG_SWITCH_TEST") != "1" {
				c.request(t, "DELETE", writerList+"/"+writers[0].ID, nil, 204, "")
				checkLiveWriters(t, c, heartbeat, p, writers[1:], "a", p.ID+"-single")
				t.Log("Surviving proxy confirmed after removing the other proxy")
			}
		}
		if os.Getenv("HA_PG_SWITCH_TEST") == "1" {
			checkLiveSwitch(t, c, reopen, heartbeat, p, rows, []string{"B", "C"}[round], faults, writers)
		}
	}()
	for _, v := range rows {
		heartbeat()
		c.request(t, "DELETE", list+"/"+v.ID, nil, 204, "")
		c.request(t, "DELETE", list+"/"+v.ID, nil, 204, "")
	}
	if len(active()) != 0 {
		t.Fatal("standby still registered after stop")
	}
}
