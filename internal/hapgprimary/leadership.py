def recovered(cluster, alias, timeline, strict, rows):
    peers = {"pg-a", "pg-b", "pg-c"} - {alias}
    members = cluster["members"]
    require(len(members) == 3 and {m["name"] for m in members} == peers | {alias})
    for m in members:
        require(m.get("timeline") == timeline and not m.get("scheduled_restart"))
        if m["name"] != alias:
            require(m["role"] in ("replica", "sync_standby") and m["state"] in ("running", "streaming"))
            require(m.get("tags", {}).get("nofailover") is True)
    require(len(rows) == 2 and {r[0] for r in rows} == peers)
    require(all(r[2] is True and r[3] is True for r in rows))
    require(not strict or any(r[1] == "sync" for r in rows))


def authority(system, alias, scope, policy):
    cluster, rows = snapshot(scope, ["leader", "members/" + alias, "initialize", "config", "maintenance", "failover"])
    leader, member, init, config, maintenance, failover = rows
    require(member and config and init and maintenance is None and failover is None)
    require(base64.b64decode(init["value"], validate=True) == system.encode())
    cfg = json.loads(base64.b64decode(config["value"], validate=True))
    require(cfg.get("pause", False) is False and policy in ("strict_sync", "async"))
    if policy == "strict_sync":
        require(cfg.get("synchronous_mode") is True and cfg.get("synchronous_mode_strict") is True
                and type(cfg.get("synchronous_node_count")) is int and cfg["synchronous_node_count"] == 1)
    record = json.loads(base64.b64decode(member["value"], validate=True))
    require(record["role"] in ("primary", "master") and record["state"] == "running")
    require(type(record["timeline"]) is int and record["timeline"] > 0)
    # Patroni etcd3 attaches both keys to the same local lease. A stale
    # registration with the same seat name cannot vouch for a new writer.
    require(leader and int(member["lease"]) == int(leader["lease"]) != 0 and int(member["create_revision"]) > 0)
    # Heartbeats may update WAL counters. The member incarnation, policy,
    # leader acquisition and timeline must survive the entire observation.
    return (leader_term(cluster, leader, alias), record["timeline"], member["lease"],
            member["create_revision"], config["mod_revision"], init["mod_revision"])


def primary(system, alias, scope, timeline):
    status = json.loads(rest("/primary"))
    require(status["role"] in ("primary", "master") and status["state"] == "running")
    require(status["patroni"]["scope"] == scope and status["patroni"]["name"] == alias)
    require(str(status["database_system_identifier"]) == system and type(status["timeline"]) is int
            and status["timeline"] == timeline)
    require(not any(status.get(k) for k in ("pause", "watchdog_failed", "scheduled_restart")))


def observe(system, alias, scope, policy, recovery=None, replacement_boot=None):
    with open("/run/supabase-ha/patroni.json") as f:
        cfg = json.load(f)
    require(cfg["name"] == alias and cfg["scope"] == scope)
    before = authority(system, alias, scope, policy)
    term, timeline = before[:2]
    primary(system, alias, scope, timeline)
    cluster = json.loads(rest("/cluster"))
    require(cluster["scope"] == scope and not cluster.get("pause") and not cluster.get("scheduled_switchover"))
    leader, = (m for m in cluster["members"] if m["role"] == "leader")
    require(leader["name"] == alias and leader["timeline"] == timeline and leader["state"] == "running")
    auth = cfg["postgresql"]["authentication"]["superuser"]
    conn = psycopg2.connect(host=alias, hostaddr="127.0.0.1", dbname="postgres",
                            user=auth["username"], password=auth["password"],
                            sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                            connect_timeout=2, options="-c statement_timeout=2000")
    with conn.cursor() as cur:
        cur.execute("""SELECT system_identifier::text, pg_is_in_recovery(),
                       current_setting('transaction_read_only'), ssl,
                       left(pg_walfile_name(pg_current_wal_lsn()),8)
                       FROM pg_control_system(), pg_stat_ssl WHERE pid=pg_backend_pid()""")
        require(cur.fetchone() == (system, False, "off", True, "%08X" % timeline))
        if replacement_boot is not None:
            cur.execute("SELECT (extract(epoch FROM pg_postmaster_start_time()) * 1000000)::bigint")
            require(cur.fetchone() == (int(replacement_boot),))
        if recovery == "recovered":
            cur.execute("SELECT pg_current_wal_flush_lsn()")
            barrier, = cur.fetchone()
            cur.execute("""SELECT r.application_name, r.sync_state,
                                  r.state = 'streaming' AND s.ssl,
                                  r.replay_lsn >= %s::pg_lsn
                           FROM pg_stat_replication r LEFT JOIN pg_stat_ssl s USING (pid)""", (barrier,))
            recovered(cluster, alias, timeline, policy == "strict_sync", cur.fetchall())
    primary(system, alias, scope, timeline)
    require(authority(system, alias, scope, policy) == before)
    print(json.dumps(dict(cluster=term[0], revision=term[1], lease=term[2], timeline=timeline)))


observe(*sys.argv[1:])
