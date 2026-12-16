# PostgreSQL and Patroni must agree. A process that is merely waiting
# in recovery without a live WAL receiver does not satisfy this check.
import json
import hashlib
from pathlib import Path
import sys

import psycopg2

# Check the completed clone, including the original key, on every recheck.
key = Path("/standby-config/pgsodium_root.key")
marker = Path("/standby-config/.ha-standby")
if key.is_symlink() or marker.is_symlink() or key.stat().st_size != 64 or marker.stat().st_size > 256:
    sys.exit(1)
if marker.read_text().split() != [sys.argv[3], sys.argv[1], hashlib.sha256(key.read_bytes()).hexdigest(), str(key)]:
    sys.exit(1)

member = json.loads(rest("/patroni"))
if member["role"] != "replica" or member["state"] not in ("running", "streaming") or not member["tags"]["nofailover"]:
    sys.exit(1)
with open("/run/supabase-ha/patroni.json") as config:
    auth = json.load(config)["postgresql"]["authentication"]["superuser"]
conn = psycopg2.connect(host=sys.argv[2], hostaddr="127.0.0.1", dbname="postgres",
                        user=auth["username"], password=auth["password"],
                        sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                        connect_timeout=2, options="-c statement_timeout=2000")
with conn.cursor() as cur:
    cur.execute("""SELECT system_identifier::text, pg_is_in_recovery(),
                   current_setting('transaction_read_only'), ssl,
                   NOT pg_is_wal_replay_paused(),
                   EXISTS (SELECT 1 FROM pg_stat_wal_receiver
                           WHERE status = 'streaming' AND sender_host = 'pg-a' AND sender_port = 5432
                           AND 'sslmode=verify-full' = ANY(string_to_array(conninfo, ' ')))
                   FROM pg_control_system(), pg_stat_ssl WHERE pid=pg_backend_pid()""")
    if cur.fetchone() != (sys.argv[1], True, 'on', True, True, True):
        sys.exit(1)
