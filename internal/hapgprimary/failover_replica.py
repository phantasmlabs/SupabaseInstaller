# Called in an owned member. Only counters and eligibility leave this process.
from psycopg2.extensions import parse_dsn
import os

system, alias, scope, source, timeline, cluster, revision, lease, mode = sys.argv[1:]
term = (int(cluster), int(revision), int(lease))
timeline = int(timeline)
require(mode in ("pin", "sample"))
with open("/run/supabase-ha/patroni.json") as f:
    cfg = json.load(f)
require(cfg["name"] == alias and cfg["scope"] == scope)
if mode == "pin":
    require(quorum(scope, source) == term)


def patroni():
    s = json.loads(rest("/patroni"))
    require(s["patroni"]["scope"] == scope and s["patroni"]["name"] == alias)
    require(s["role"] == "replica" and s["state"] in ("running", "streaming", "in archive recovery"))
    require(str(s["database_system_identifier"]) == system and s["timeline"] == timeline)
    require(not any(s.get(k) for k in ("pause", "scheduled_restart", "pending_restart", "watchdog_failed")))
    tags = s.get("tags", {})
    eligible = tags.get("nofailover", False) is False and tags.get("failover_priority", 1) > 0
    return eligible, tags.get("nosync", False) is False


def upstream(dsn):
    params = parse_dsn(dsn)
    require(params.get("host") == source and not params.get("hostaddr"))
    require(params.get("port", "5432") == "5432" and params.get("sslmode") == "verify-full")


eligible, sync_allowed = patroni()
auth = cfg["postgresql"]["authentication"]["superuser"]
conn = psycopg2.connect(host=alias, hostaddr="127.0.0.1", dbname="postgres",
                       user=auth["username"], password=auth["password"],
                       sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                       connect_timeout=2, options="-c statement_timeout=2000 -c default_transaction_read_only=on")
with conn.cursor() as cur:
    cur.execute(REPLICA_QUERY)
    identity, recovery, readonly, tls, pause, tli, lsn, started, dsn, status, received, host, port, active = cur.fetchone()
    require((identity, recovery, readonly, tls, pause, tli) == (system, True, "on", True, "not paused", timeline))
    require(lsn is not None and int(lsn) > 0 and started > 0)
    upstream(dsn)
    if status is not None or mode == "pin":
        require((status, received, host, port) == ("streaming", timeline, source, 5432))
        upstream(active)
    else:
        require(received is None and host is None and port is None and active is None)
    cur.execute("SELECT current_setting('data_directory')")
    path, = cur.fetchone()
    st = os.statvfs(path)
    require(st.f_bavail > 0 and not st.f_flag & os.ST_RDONLY)
require(patroni() == (eligible, sync_allowed))
if mode == "pin":
    require(quorum(scope, source) == term)
print(json.dumps(dict(started=started, replay=int(lsn), sync_allowed=sync_allowed, eligible=eligible)))
