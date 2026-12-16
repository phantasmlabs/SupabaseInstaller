package hapgprimary

import (
	"context"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// Probe from the already owned database container. The proxy never receives
// the SQL secret or a private key. Match the observed server to Patroni's
// leader independently of the writer alias used for certificate validation.
const writerCheck = `
import json, socket, sys, psycopg2
writer, leader, action = sys.argv[1:]
with open('/run/supabase-ha/patroni.json') as f:
    password = json.load(f)['postgresql']['authentication']['superuser']['password']
def check(host, server, expected_replica):
    conn = psycopg2.connect(host=host, user='authenticator', password=password,
        dbname='postgres', sslmode='verify-full', sslrootcert='/run/supabase-ha/tls/pg-ca.crt',
        connect_timeout=3, options='-c statement_timeout=2000')
    with conn.cursor() as cur:
        cur.execute("SELECT host(inet_server_addr()), pg_is_in_recovery(), current_setting('transaction_read_only')")
        addr, replica, readonly = cur.fetchone()
        if replica != expected_replica or readonly != ('on' if replica else 'off'):
            sys.exit(1)
        if addr not in {ip[4][0] for ip in socket.getaddrinfo(server,5432)}:
            sys.exit(1)
    conn.close()

# A standby lacking the opt-in HBA would break access on the next handoff.
if action == 'start':
    for member in ('pg-a', 'pg-b', 'pg-c'):
        check(member, member, member != leader)
check(writer, leader, False)
`

func (r Runner) CheckWriter(ctx context.Context, q contracts.HAWriterRequest) error {
	if !q.ValidAt(time.Now()) || q.Action != "start" && q.Action != "check" || !digest.MatchString(r.Image) {
		return unavailable
	}
	w := q.DCS.Workspace
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	if w.Seat != "A" {
		m.asStandby(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	}
	id, err := m.runningID(ctx, docker)
	if err != nil {
		return err
	}
	_, err = docker(ctx, nil, "container", "exec", id, "python3", "-c", writerCheck, "writer-"+strings.ToLower(w.Seat), "pg-"+strings.ToLower(q.Leader), q.Action)
	if err != nil {
		return unavailable
	}
	return nil
}
