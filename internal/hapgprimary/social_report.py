# Appended to rest.py in the pinned PostgreSQL container.
import psycopg2


def primary():
    state = json.loads(rest("/primary"))
    if state.get("role") not in ("master", "primary") or state.get("state") != "running":
        sys.exit(1)


primary()
with open("/run/supabase-ha/patroni.json") as config:
    auth = json.load(config)["postgresql"]["authentication"]["superuser"]
conn = psycopg2.connect(host=sys.argv[2], hostaddr="127.0.0.1", dbname="postgres",
                        user=auth["username"], password=auth["password"],
                        sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                        connect_timeout=2, options="-c statement_timeout=5000 -c default_transaction_read_only=on")
with conn.cursor() as cur:
    cur.execute("""SELECT system_identifier::text, pg_is_in_recovery(),
                   current_setting('transaction_read_only'), ssl
                   FROM pg_control_system(), pg_stat_ssl WHERE pid=pg_backend_pid()""")
    if cur.fetchone() != (sys.argv[1], False, "on", True):
        sys.exit(1)
    cur.execute("SELECT coalesce(json_agg(report),'[]'::json) FROM (" + sys.argv[3] + ") report")
    rows = cur.fetchone()[0]
conn.close()
primary()
print(json.dumps(rows, separators=(",", ":")))
