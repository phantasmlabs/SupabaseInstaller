# Appended to rest.py inside the inspected Patroni member.
import psycopg2

expected, nonce, digest = sys.stdin.read().splitlines()
with open("/run/supabase-ha/patroni.json") as config:
    auth = json.load(config)["postgresql"]["authentication"]["superuser"]


def check(enroll):
    conn = psycopg2.connect(host=sys.argv[2], hostaddr="127.0.0.1", dbname="postgres",
                            user=auth["username"], password=auth["password"],
                            sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                            connect_timeout=2, options="-c statement_timeout=5000 -c search_path=pg_catalog")
    try:
        with conn, conn.cursor() as cur:
            cur.execute("""SELECT system_identifier::text, pg_is_in_recovery(), ssl
                           FROM pg_control_system(), pg_stat_ssl WHERE pid=pg_backend_pid()""")
            system, replica, tls = cur.fetchone()
            if system != sys.argv[1] or not tls:
                sys.exit(1)
            if replica:
                cur.execute("""SELECT NOT pg_is_wal_replay_paused() AND EXISTS
                               (SELECT FROM pg_stat_wal_receiver WHERE status='streaming')""")
                if cur.fetchone() != (True,):
                    sys.exit(1)
            elif enroll:
                cur.execute("LOCK TABLE pg_db_role_setting IN SHARE ROW EXCLUSIVE MODE")
            cur.execute("""SELECT old IS NOT NULL, marker,
                (old IS NULL OR encode(sha256(convert_to(%s||':'||old,'UTF8')),'hex')=%s)
                AND marker IS NOT DISTINCT FROM
                   (SELECT substr(v,length('sbi.ha_jwt_v1=')+1) FROM pg_db_role_setting s,unnest(s.setconfig) v
                    WHERE setdatabase=(SELECT oid FROM pg_database WHERE datname='postgres')
                      AND setrole=0 AND starts_with(v,'sbi.ha_jwt_v1='))
                AND NOT EXISTS (SELECT FROM pg_db_role_setting s,unnest(s.setconfig) v
                    WHERE setdatabase=(SELECT oid FROM pg_database WHERE datname='postgres')
                      AND setrole=0 AND starts_with(v,'app.settings.jwt_secret=')
                      AND substr(v,length('app.settings.jwt_secret=')+1) IS DISTINCT FROM old)
                FROM (SELECT current_setting('app.settings.jwt_secret',true) AS old,
                             current_setting('sbi.ha_jwt_v1',true) AS marker) evidence""", (nonce, digest))
            legacy, marker, valid = cur.fetchone()
            if not valid or marker not in (None, expected):
                sys.exit(1)
            if marker is None:
                if not legacy or (not replica and not enroll):
                    sys.exit(1)
                if not replica:
                    # Patroni /primary requires the live leader lock. A replica
                    # can validate an old cluster but never registers a key.
                    rest("/primary")
                    cur.execute("ALTER DATABASE postgres SET sbi.ha_jwt_v1 TO %s", (expected,))
                    rest("/primary")
                    return True
    finally:
        conn.close()
    return False


if check(True):
    check(False)
print("verified")
