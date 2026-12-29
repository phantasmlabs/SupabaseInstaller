# Runs inside the pinned primary, following rest.py and quorum.py.
import hashlib
import hmac
from psycopg2 import extensions, sql


def derive(password, purpose, manifest):
    raw = hmac.digest(password.encode(), ("supabase-manager/" + purpose + "/v1\0" + manifest).encode(), "sha256")
    return base64.urlsafe_b64encode(raw).decode().rstrip("=")


def verifier_matches(name, password, verifier):
    if verifier.startswith("md5"):
        return hmac.compare_digest(verifier, "md5" + hashlib.md5((password + name).encode()).hexdigest())
    scheme, params, keys = verifier.split("$")
    rounds, salt = params.split(":")
    require(scheme == "SCRAM-SHA-256" and 1 <= int(rounds) <= 1000000)
    key = hashlib.pbkdf2_hmac("sha256", password.encode(), base64.b64decode(salt, validate=True), int(rounds))
    stored = hashlib.sha256(hmac.digest(key, b"Client Key", "sha256")).digest()
    server = hmac.digest(key, b"Server Key", "sha256")
    return hmac.compare_digest(keys, ":".join(base64.b64encode(k).decode() for k in (stored, server)))


def migrate(cur, password, metadata, apply):
    # All DDL, including role creation, shares the _supabase transaction.
    cur.execute("SET LOCAL search_path=pg_catalog")
    cur.execute("SELECT pg_try_advisory_xact_lock(733211944136)")
    require(cur.fetchone() == (True,))
    cur.execute("""SELECT rolname,rolpassword FROM pg_authid WHERE rolcanlogin AND rolname IN
                ('authenticator','supabase_auth_admin','supabase_storage_admin','ha_pool_meta')""")
    roles = dict(cur.fetchall())
    change = []
    for name in ("authenticator", "supabase_auth_admin", "supabase_storage_admin"):
        require(verifier_matches(name, password, roles[name]))
        if roles[name].startswith("md5"):
            change.append(name)
    cur.execute("SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname='_supavisor'")
    owner = cur.fetchone()
    if "ha_pool_meta" in roles:
        require(owner == ("ha_pool_meta",) and verifier_matches("ha_pool_meta", metadata, roles["ha_pool_meta"]))
        cur.execute("""SELECT NOT (rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls)
                AND NOT EXISTS (SELECT FROM pg_auth_members WHERE member=r.oid OR roleid=r.oid)
                AND has_database_privilege(oid,current_database(),'CONNECT')
                AND EXISTS (SELECT FROM pg_db_role_setting WHERE setrole=r.oid
                    AND setdatabase=(SELECT oid FROM pg_database WHERE datname=current_database())
                    AND 'search_path=_supavisor, pg_catalog'=ANY(setconfig))
                FROM pg_roles r WHERE rolname='ha_pool_meta'""")
        require(cur.fetchone() == (True,))
        if not change:
            return "ready"
    else:
        require(owner in (None, ("supabase_admin",), ("postgres",)))
        cur.execute("""SELECT EXISTS (SELECT FROM pg_roles WHERE rolname='ha_pool_meta')
                OR EXISTS (SELECT FROM pg_depend WHERE refclassid='pg_namespace'::regclass
                    AND refobjid=to_regnamespace('_supavisor'))""")
        require(cur.fetchone() == (False,))
    if not apply:
        return "upgrade-required"
    # Send precomputed SCRAM verifiers, never a cleartext password in SQL.
    for name in change:
        encoded = extensions.encrypt_password(password, name, cur.connection, "scram-sha-256")
        cur.execute(sql.SQL("ALTER ROLE {} PASSWORD %s").format(sql.Identifier(name)), (encoded,))
    if "ha_pool_meta" not in roles:
        encoded = extensions.encrypt_password(metadata, "ha_pool_meta", cur.connection, "scram-sha-256")
        cur.execute("CREATE ROLE ha_pool_meta LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD %s", (encoded,))
        cur.execute("GRANT CONNECT ON DATABASE _supabase TO ha_pool_meta")
        cur.execute("CREATE SCHEMA IF NOT EXISTS _supavisor")
        cur.execute("ALTER SCHEMA _supavisor OWNER TO ha_pool_meta")
        cur.execute("ALTER ROLE ha_pool_meta IN DATABASE _supabase SET search_path TO _supavisor, pg_catalog")
    return "upgraded"


def main():
    system, alias, scope, manifest, action = sys.argv[1:]
    with open("/run/supabase-ha/patroni.json") as file:
        cfg = json.load(file)
    require(alias == "pg-a" and cfg["name"] == alias and cfg["scope"] == scope)
    auth = cfg["postgresql"]["authentication"]
    password = auth["superuser"]["password"]
    require(auth["superuser"]["username"] == "supabase_admin" and
            hmac.compare_digest(auth["replication"]["password"], derive(password, "replication", manifest)))
    before = quorum(scope, alias)
    state = json.loads(rest("/primary"))
    require(state["role"] in ("primary", "master") and state["state"] == "running"
            and str(state["database_system_identifier"]) == system and not state.get("pause"))
    cluster = json.loads(rest("/cluster"))
    require(cluster["scope"] == scope and not cluster.get("pause") and not cluster.get("scheduled_switchover"))
    conn = psycopg2.connect(host=alias, hostaddr="127.0.0.1", dbname="_supabase", user="supabase_admin",
                            password=password, sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                            connect_timeout=3, options="-c statement_timeout=5000 -c lock_timeout=2000")
    conn.set_session(readonly=action != "apply")
    with conn, conn.cursor() as cur:
        cur.execute("""SELECT system_identifier::text, pg_is_in_recovery(), ssl, current_setting('hba_file')
                    FROM pg_control_system(), pg_stat_ssl WHERE pid=pg_backend_pid()""")
        require(cur.fetchone() == (system, False, True, "/run/supabase-ha/writer_hba.conf"))
        cur.execute("""SELECT database[1],user_name[1] FROM pg_hba_file_rules WHERE type='hostssl'
                    AND auth_method='scram-sha-256' AND error IS NULL""")
        require({("postgres", "supabase_auth_admin"), ("postgres", "supabase_storage_admin"),
                 ("_supabase", "ha_pool_meta")}.issubset(cur.fetchall()))
        metadata = derive(password, "ha-pool-meta", manifest)
        result = migrate(cur, password, metadata, action == "apply")
        if result == "upgraded":
            require(migrate(cur, password, metadata, False) == "ready")
        require(quorum(scope, alias) == before)
    print(result)
