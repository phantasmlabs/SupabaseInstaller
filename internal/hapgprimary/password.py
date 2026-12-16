# Executed only inside a pinned Patroni container. Helpers from rest.py, quorum.py
# and upgrade_apps.py are prepended. Input after the script is never part of argv.
import os
from pathlib import Path
import signal
import tempfile
import time
from psycopg2.extras import PhysicalReplicationConnection


def role_secrets(password, manifest):
    roles = dict.fromkeys(("supabase_admin", "authenticator", "supabase_auth_admin", "supabase_storage_admin",
                           "supabase_functions_admin", "pgbouncer"), password)
    roles["ha_pool_meta"] = derive(password, "ha-pool-meta", manifest)
    roles["ha_repl"] = derive(password, "replication", manifest)
    return roles


def credential_state(cur, old, new):
    cur.execute("SELECT rolname,rolpassword FROM pg_authid WHERE rolcanlogin AND rolname=ANY(%s)",
                (list(old) + ["postgres"],))
    stored = dict(cur.fetchall())
    # Some image generations initialize postgres separately. Leave unrelated credentials untouched.
    if stored.get("postgres") and any(verifier_matches("postgres", v["supabase_admin"], stored["postgres"])
                                      for v in (old, new)):
        old["postgres"] = old["supabase_admin"]
        new["postgres"] = new["supabase_admin"]
    matching = [all(verifier_matches(name, value, stored[name]) for name, value in roles.items())
                for roles in (old, new)]
    require(sum(matching) == 1)
    if matching[1]:
        require(all(stored[name].startswith("SCRAM-SHA-256$") for name in new))
    return matching[1]


def replace_private(path, raw):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        f.write(raw)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, path)


def reload_member(path, cfg, old, new):
    auth = cfg["postgresql"]["authentication"]
    auth["superuser"]["password"] = cfg["restapi"]["authentication"]["password"] = new["supabase_admin"]
    auth["replication"]["password"] = new["ha_repl"]
    pgpass = path.with_name("pgpass")
    require(cfg["postgresql"]["pgpass"] == str(pgpass) and not pgpass.is_symlink())
    if pgpass.exists():
        lines = pgpass.read_text().splitlines()
        require(all(line.endswith((":ha_repl:" + old["ha_repl"], ":ha_repl:" + new["ha_repl"]))
                    for line in lines))
        replace_private(pgpass, "".join(line.rsplit(":", 1)[0] + ":" + new["ha_repl"] + "\n"
                                        for line in lines).encode())
    replace_private(path, json.dumps(cfg).encode())
    os.kill(1, signal.SIGHUP)


def check_new_connections(alias, system, new):
    # Exercise a new physical connection, rather than trusting an existing WAL stream.
    options = dict(host=alias, hostaddr="127.0.0.1", sslmode="verify-full",
                   sslrootcert="/run/supabase-ha/tls/pg-ca.crt", connect_timeout=3)
    replication = psycopg2.connect(connection_factory=PhysicalReplicationConnection, user="ha_repl",
                                   password=new["ha_repl"], **options)
    try:
        with replication.cursor() as cur:
            cur.execute("IDENTIFY_SYSTEM")
            require(str(cur.fetchone()[0]) == system)
    finally:
        replication.close()
    for user in ("ha_pool_meta", "supabase_auth_admin", "authenticator", "supabase_storage_admin"):
        db = "_supabase" if user == "ha_pool_meta" else "postgres"
        conn = psycopg2.connect(dbname=db, user=user, password=new[user], **options)
        try:
            with conn.cursor() as cur:
                cur.execute("SELECT current_user")
                require(cur.fetchone() == (user,))
        finally:
            conn.close()


def rotate_member():
    system, alias, scope, manifest, phase, leader, cluster = sys.argv[1:]
    previous, desired, expected = json.load(sys.stdin.buffer)
    old, new = role_secrets(previous, manifest), role_secrets(desired, manifest)
    path = Path("/run/supabase-ha/patroni.json")
    require(not path.is_symlink() and not path.stat().st_mode & 0o077)
    cfg = json.loads(path.read_bytes())
    require(cfg["scope"] == scope and cfg["name"] == alias)
    auth = cfg["postgresql"]["authentication"]
    admin = cfg["restapi"]["authentication"]
    password = auth["superuser"]["password"]
    require(password in (previous, desired) and auth["superuser"]["username"] == "supabase_admin"
            and admin == {"username": "admin", "password": password}
            and auth["replication"]["username"] == "ha_repl"
            and auth["replication"]["password"] == derive(password, "replication", manifest))
    primary = alias == leader
    epoch = quorum(scope, leader)
    term = str(epoch[1]) + ":" + str(epoch[2])
    require(str(epoch[0]) == cluster and (not expected or expected == term))
    state = json.loads(rest("/cluster"))
    require(state["scope"] == scope and not state.get("pause") and not state.get("scheduled_switchover")
            and sorted(m["name"] for m in state["members"]) == ["pg-a", "pg-b", "pg-c"]
            and [m["name"] for m in state["members"] if m["role"] == "leader"] == [leader])
    require(not any(m.get("scheduled_restart") for m in state["members"]))
    state = json.loads(rest("/primary" if primary else "/patroni"))
    require(str(state["database_system_identifier"]) == system and not state.get("pause"))
    require(state["role"] in ("master", "primary") if primary else state["role"] == "replica")
    require(phase in ("inspect", "commit", "reload", "verify") and (phase != "commit" or primary))
    require(state["state"] == "running" if primary else state["state"] in ("running", "streaming"))
    if phase == "reload":
        reload_member(path, cfg, old, new)
    deadline = time.monotonic() + (24 if phase == "verify" else 0)
    while True:
        try:
            if phase == "verify":
                require(password == desired)
                # Authenticated local administration confirms the reload took effect.
                rest("/reload", admin)
            changed = rotate_sql(system, alias, leader, scope, epoch, phase, password, old, new)
            if phase == "verify" and changed:
                check_new_connections(alias, system, new)
            if phase != "verify" or changed:
                break
        except (psycopg2.OperationalError, OSError, http.client.HTTPException, SystemExit):
            if phase != "verify":
                raise
        require(time.monotonic() < deadline)
        time.sleep(1)
    require(quorum(scope, leader) == epoch)
    print(json.dumps({"term": term, "changed": changed}))


def rotate_sql(system, alias, leader, scope, epoch, phase, password, old, new):
    primary = alias == leader
    conn = None
    for candidate in dict.fromkeys([password, new["supabase_admin"], old["supabase_admin"]]):
        try:
            conn = psycopg2.connect(host=alias, hostaddr="127.0.0.1", dbname="postgres", user="supabase_admin",
                    password=candidate, sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                    connect_timeout=3, options="-c statement_timeout=6000 -c lock_timeout=2000 -c search_path=pg_catalog")
            break
        except psycopg2.OperationalError:
            continue
    require(conn is not None)
    try:
        conn.set_session(readonly=phase != "commit")
        with conn, conn.cursor() as cur:
            cur.execute("""SELECT system_identifier::text,pg_is_in_recovery(),ssl,
                        current_setting('server_version_num')::int / 10000, current_setting('hba_file')
                        FROM pg_control_system(),pg_stat_ssl WHERE pid=pg_backend_pid()""")
            require(cur.fetchone() == (system, not primary, True, 17, "/run/supabase-ha/writer_hba.conf"))
            cur.execute("""SELECT bool_and(error IS NULL AND auth_method IN ('reject','scram-sha-256')),
                        bool_or(type='hostssl' AND auth_method='scram-sha-256' AND user_name[1]='supabase_admin'
                                AND address='127.0.0.1') FROM pg_hba_file_rules""")
            require(cur.fetchone() == (True, True))
            if phase == "commit":
                cur.execute("SELECT pg_try_advisory_xact_lock(733211944136)")
                require(cur.fetchone() == (True,))
            cur.execute("""SELECT NOT EXISTS(SELECT FROM pg_stat_activity WHERE backend_type='client backend'
                        AND usename IS DISTINCT FROM 'supabase_admin') AND NOT EXISTS(SELECT FROM pg_prepared_xacts)""")
            require(cur.fetchone() == (True,))
            changed = credential_state(cur, old, new)
            require(candidate == (new if changed else old)["supabase_admin"])
            if phase == "verify" or phase == "commit" and not changed:
                if primary:
                    cur.execute("""SELECT r.application_name, r.state='streaming' AND r.usename='ha_repl'
                                AND r.replay_lsn IS NOT NULL AND s.ssl FROM pg_stat_replication r
                                LEFT JOIN pg_stat_ssl s USING(pid) WHERE r.state!='startup' ORDER BY 1""")
                    streams = cur.fetchall()
                    require([r[0] for r in streams] == sorted({"pg-a", "pg-b", "pg-c"} - {leader})
                            and all(r[1] for r in streams))
                else:
                    cur.execute("""SELECT NOT pg_is_wal_replay_paused() FROM pg_stat_wal_receiver
                                WHERE status='streaming' AND sender_host=%s AND sender_port=5432
                                AND 'sslmode=verify-full'=ANY(string_to_array(conninfo,' '))""", (leader,))
                    require(cur.fetchone() == (True,))
            if phase == "commit" and not changed:
                for name, value in new.items():
                    encoded = extensions.encrypt_password(value, name, conn, "scram-sha-256")
                    cur.execute(sql.SQL("ALTER ROLE {} PASSWORD %s").format(sql.Identifier(name)), (encoded,))
                changed = credential_state(cur, old, new)
                require(changed)
            require(quorum(scope, leader) == epoch)
        return changed
    finally:
        conn.close()


rotate_member()
