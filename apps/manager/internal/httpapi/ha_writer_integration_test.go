//go:build integration

package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

const writerList = "/api/ha/writers"

func liveWriters(t *testing.T, c *nodeHTTPClient) []contracts.HAWriter {
	return bootstrapReply[struct{ Writers []contracts.HAWriter }](t, c.request(t, "GET", writerList, nil, 200, "")).Writers
}

func stopLiveWriters(t *testing.T, c *nodeHTTPClient, heartbeat func(), p contracts.HAPrimary) {
	heartbeat()
	for _, w := range liveWriters(t, c) {
		if w.PrimaryID == p.ID {
			c.request(t, "DELETE", writerList+"/"+w.ID, nil, 204, "")
		}
	}
}

func startLiveWriters(t *testing.T, c *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), p contracts.HAPrimary, rows []contracts.HAStandby) []contracts.HAWriter {
	for _, seat := range []string{"A", "B"} {
		heartbeat()
		t.Log("Starting private writer", seat)
		w := bootstrapReply[contracts.HAWriter](t, c.request(t, "POST", serverList+"/"+p.ServerID+"/writers/"+seat, nil, 201, ""))
		if w.PrimaryID != p.ID || w.State != "running" || w.Seat != seat || w.Port != 5432 || w.SystemID != p.SystemID {
			t.Fatal("writer identity mismatch")
		}
	}
	c.handler = reopen()
	heartbeat()
	writers := liveWriters(t, c)
	if len(writers) != 2 {
		t.Fatal("lost writers on restart")
	}
	for _, row := range rows {
		c.request(t, "DELETE", "/api/ha/standbys/"+row.ID, nil, 409, "HA_STANDBY_CONFLICT")
	}
	checkLiveWriters(t, c, heartbeat, p, writers, "a", p.ID)
	return writers
}

const writerInsert = `
import json,sys,psycopg2
alias, marker = sys.argv[1:]
password=json.load(open('/run/supabase-ha/patroni.json'))['postgresql']['authentication']['superuser']['password']
if alias=='grant':
    conn=psycopg2.connect(host='/var/run/postgresql',user='supabase_admin',password=password,dbname='postgres',connect_timeout=2,options='-c statement_timeout=6000')
    with conn:
        with conn.cursor() as c:
            c.execute("grant insert on public.ha_standby_fixture to authenticator")
    sys.exit()
conn=psycopg2.connect(host=alias,target_session_attrs='read-write',user='authenticator',password=password,dbname='postgres',sslmode='verify-full',
    sslrootcert='/run/supabase-ha/tls/pg-ca.crt',connect_timeout=3,options='-c statement_timeout=6000')
with conn:
    with conn.cursor() as c:
        c.execute('insert into public.ha_standby_fixture values (%s)',(marker,))
`

func checkLiveWriters(t *testing.T, c *nodeHTTPClient, heartbeat func(), p contracts.HAPrimary, writers []contracts.HAWriter, leader, marker string) {
	if len(writers) == 0 {
		return
	}
	name := "sbi-ha-" + p.ServerID + "-pg-"
	if _, err := fixtureDocker("exec", name+leader, "python3", "-c", writerInsert, "grant", ""); err != nil {
		t.Fatal("grant marker insert")
	}
	path := "/api/ha/primaries/" + p.ID + "/writer-routes"
	heartbeat()
	if len(writers) == 2 {
		routes := bootstrapReply[struct {
			Hosts []string
			Seat  string
		}](t, c.request(t, "POST", path, nil, 200, ""))
		if strings.Join(routes.Hosts, ",") != "writer-a,writer-b" || routes.Seat != strings.ToUpper(leader) {
			t.Fatal("wrong verified writer routes")
		}
	} else {
		c.request(t, "POST", path, nil, 409, "HA_WRITER_CHANGED")
	}
	for _, w := range writers {
		heartbeat()
		v := bootstrapReply[contracts.HAWriter](t, c.request(t, "POST", writerList+"/"+w.ID+"/verify", nil, 200, ""))
		if v != w {
			t.Fatal("changed writer identity")
		}
		alias := "writer-" + strings.ToLower(w.Seat)
		if len(writers) == 1 {
			// The first endpoint has been removed. Let libpq pick the survivor.
			alias = "writer-" + strings.ToLower(map[string]string{"A": "B", "B": "A"}[w.Seat]) + "," + alias
		}
		key := marker + "-" + alias
		if _, err := fixtureDocker("exec", name+"c", "python3", "-c", writerInsert, alias, key); err != nil {
			t.Fatal("writer insert failed", alias)
		}
		for _, seat := range []string{"a", "b", "c"} {
			if seat != leader {
				if _, err := fixtureDocker("exec", name+seat, "python3", "-c", replicationTest, seat, key, leader); err != nil {
					t.Fatal("writer marker not replayed", alias, seat)
				}
			}
		}
	}
	t.Logf("Verified %d private proxy connection(s) to %s and replay on both replicas", len(writers), leader)
}

func checkPrivateSQLRevoked(t *testing.T, p contracts.HAPrimary) {
	const script = `
import json,psycopg2
password=json.load(open('/run/supabase-ha/patroni.json'))['postgresql']['authentication']['superuser']['password']
for name in ['pg-a','pg-b','pg-c']:
    try:
        psycopg2.connect(host=name,user='authenticator',password=password,dbname='postgres',sslmode='verify-full',
            sslrootcert='/run/supabase-ha/tls/pg-ca.crt',connect_timeout=3)
    except psycopg2.OperationalError as e:
        if 'pg_hba.conf' in str(e): continue
    raise SystemExit(1)
`
	if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-c", "python3", "-c", script); err != nil {
		t.Fatal("private SQL access was not explicitly rejected after opt-out")
	}
	t.Log("All members rejected private SQL after opt-out and restart")
}
