# Run inside the exact managed container. No credentials leave the tmpfs.
import json
import sys

import psycopg2

member = json.loads(rest("/primary"))
if member.get("role") not in ("master", "primary") or member["state"] != "running":
    sys.exit(1)
with open("/run/supabase-ha/patroni.json") as config:
    auth = json.load(config)["postgresql"]["authentication"]["superuser"]
conn = psycopg2.connect(host="pg-a", hostaddr="127.0.0.1", dbname="postgres",
                        user=auth["username"], password=auth["password"],
                        sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                        connect_timeout=2, options="-c statement_timeout=2000")
with conn.cursor() as cur:
    cur.execute("""SELECT system_identifier::text, pg_is_in_recovery(),
                   current_setting('transaction_read_only'), ssl
                   FROM pg_control_system(), pg_stat_ssl WHERE pid=pg_backend_pid()""")
    if cur.fetchone() != (sys.argv[1], False, 'off', True):
        sys.exit(1)
