"""Inject failures only by the container IDs returned by this lab's own create calls."""
import json
import time

from fixture import DCS, NODES, WRITERS
from scenarios import TTL, require, wait


def router_loss(lab, leader):
    lab.d.act("kill", WRITERS[0])
    require(lab.d.state(WRITERS[0]) == "exited", "failed to isolate a write route")
    lab.write(",".join(WRITERS), "one route down")
    require(lab.query("writer", "SELECT NOT pg_is_in_recovery();") == "t",
            "shared service alias did not resolve to a remaining writer")
    wait("GoTrue and PostgREST pool reconnect", lab.auth, limit=50)
    require(lab.lock() == leader and lab.role(leader) == "primary", "route loss caused a promotion")
    lab.d.act("start", WRITERS[0])
    wait("restarted route", lambda: lab.routes(leader))
    lab.log("one write endpoint lost and returned", unchangedLeader=leader, multiHostReconnect=True,
            sharedServiceName=True, authenticatedGoTrueRead=True)


def crash(lab, leader, timeline):
    """Prove takeover of a hard-stopped container, with a deliberately stale non-sync peer."""
    target = wait("synchronous failover candidate", lambda: lab.sync(leader))
    lagging = next(n for n in NODES if n not in (target, leader))
    lab.await_slots(leader, [target])
    lab.sql(lagging, "SELECT pg_wal_replay_pause();")
    wait("paused replay", lambda: lab.sql(lagging, "SELECT pg_get_wal_replay_pause_state();") == "paused")
    lab.sql(leader, """CREATE TABLE public.ha_wal_load AS
                     SELECT i, md5(i::text) FROM generate_series(1, 16000) AS t(i);""")
    lab.write("writer-a", "before hard stop")
    replay = lab.sql(lagging, "SELECT pg_last_wal_replay_lsn();")
    lag = int(lab.sql(leader, f"SELECT pg_wal_lsn_diff(pg_current_wal_lsn(),'{replay}');"))
    # A synchronous commit may be flushed before it is visible on the
    # standby. Verify replay, then recheck eligibility immediately before kill.
    wait("candidate to replay every acknowledged write", lambda: lab.replicated([target]), limit=12)
    require(lag > 262144, "injected replay lag below threshold: " + str(lag))
    require(lab.sync(leader) == target, "synchronous candidate changed before the fault")
    require(lab.majority(3), "not all three etcd members available before the fault")
    remaining = tuple(n for n in NODES if n != leader)
    started = time.monotonic()
    lab.d.act("kill", leader)
    require(lab.d.state(leader) == "exited", "old primary is not fenced")
    stopped = round((time.monotonic() - started) * 1000)

    def elected():
        owner = lab.lock()
        require(owner != lagging and lab.role(lagging) != "primary", "a lagging standby was promoted")
        return owner == target and lab.role(target) == "primary"

    wait("automatic Patroni takeover", elected, limit=110)
    promoted = round((time.monotonic() - started) * 1000)
    require(lab.d.state(leader) == "exited", "old primary returned before reinitialization")
    lab.sql(lagging, "SELECT pg_wal_replay_resume();")
    wait("eligible synchronous peer", lambda: lab.sync(target) == lagging and lab.routes(target))
    lab.write("writer-b", "automatic takeover")
    wait("authenticated reads after takeover", lab.auth, limit=75)
    recovered = round((time.monotonic() - started) * 1000)
    require(recovered <= 300000, "automatic takeover exceeded the lab's five-minute target")
    lab.log("old primary killed without a promotion command", stopped=leader, stoppedMs=stopped, slotSyncedBefore=True,
            availableCandidate=target, stalePeer=lagging, replayLagBytes=lag,
            observedPromotionMs=promoted, firstWriteAndAuthMs=recovered)
    after = lab.evidence(target, "automatic takeover", remaining)
    require(after > timeline, "takeover timeline did not advance")
    # Do not restart the failed primary against its old data. Keep its
    # volume isolated until teardown, clone a new PGDATA into a new volume.
    reclone(lab, leader, target, after)
    return target


def reclone(lab, leader, target, after):
    old_data = lab.data[leader]
    lab.d.discard(leader)
    lab.member(leader, source=target, replacement=True)
    require(lab.data[leader] != old_data, "attempted to reuse the failed primary's disk")
    rejoin = lab.evidence(target, "fresh clone returned in standby role")
    require(after == rejoin and lab.role(leader) == "replica", "old primary reclaimed leadership")


def quorum_loss(lab, leader):
    winner = quorum_window(lab, leader)
    return winner, lab.evidence(winner, "three-member DCS restored")


def quorum_window(lab, leader):
    """Common fencing exercise for database-only and full application labs."""
    require(lab.stable(leader), "quorum drill needs a healthy cluster")
    started = time.monotonic()
    lab.d.act("kill", DCS[1], DCS[2])
    require(all(lab.d.state(n) == "exited" for n in DCS[1:]), "failed to remove the DCS majority")
    # Observe PostgreSQL directly as well as the routers. Removing upstreams
    # alone cannot demonstrate that the old primary relinquished writes.
    def no_writers():
        roles = {node: lab.role(node) for node in NODES}
        require(all(roles[n] != "primary" for n in NODES if n != leader), "promotion without quorum")
        return "primary" not in roles.values() and all(
            lab.query(n, "SELECT current_setting('transaction_read_only');", True) != "off" for n in WRITERS)
    wait("demotion after majority loss", no_writers, limit=65)
    elapsed = round((time.monotonic() - started) * 1000)
    until = max(started + TTL + 3, time.monotonic() + 3)
    while time.monotonic() < until:
        require(no_writers(), "a primary returned without a DCS majority")
        time.sleep(1)
    probe = f"BEGIN; INSERT INTO public.ha_commits VALUES (-1, '{lab.owner}') RETURNING id; ROLLBACK;"
    for node in NODES:
        require(lab.api(node, "primary") is None and lab.sql(node, probe, True) is None,
                "a member still offers primary writes without a DCS majority")
    for route in WRITERS:
        require(lab.query(route, probe, True) is None, "a route accepted a write without quorum")
    require(not lab.majority(), "unexpected DCS quorum")
    lab.log("no writable member or write route after majority loss", demotionObservedMs=elapsed,
            observedMs=round((time.monotonic() - started)*1000), failedWritePaths=len(NODES)+len(WRITERS),
            stoppedMembers=list(DCS[1:]))
    lab.d.act("start", DCS[1], DCS[2])
    wait("three-member DCS recovery", lambda: lab.majority(3))

    def recovered_owner():
        owner = lab.lock()
        return owner if owner and lab.stable(owner) else None

    winner = wait("writable primary after quorum recovery", recovered_owner, limit=100)
    lab.write("writer-a", "quorum recovered")
    return winner


def isolated_role(lab, node):
    """Network reachability alone cannot establish demotion. Check inside the old node."""
    require(lab.d.state(node) == "running", "lost the direct local probe to the isolated node")
    role = lab.role(node)
    if role:
        return role
    # A transient SQL failure is insufficient. Require no postmaster pidfile
    # or process before we accept that PostgreSQL is actually stopped.
    probe = """test ! -e "$PGDATA/postmaster.pid"
processes=$(ps -o comm)
if printf '%s\n' "$processes" | grep -qx postgres; then exit 1; fi"""
    if lab.d.run(node, "sh", "-ec", probe, optional=True) is not None:
        return "stopped"
    return None


def refresh_stale_slot(lab, leader, timeline):
    """A demoted origin can retain a local logical slot instead of a synchronized one."""
    for node in NODES:
        if node == leader:
            continue
        old_origin = lab.sql(node, """
            SELECT failover AND NOT synced AND NOT temporary AND NOT active
            FROM pg_replication_slots WHERE slot_name='ha_events';""")
        if old_origin != "t":
            continue
        # Never drop a local slot or reset PGDATA to repair it. Rebuild only
        # a proven standby on a fresh volume before the next fault.
        require(lab.stable(leader) and lab.role(node) == "replica" and lab.replicated(),
                "cannot replace a former primary without a healthy cluster")
        lab.d.act("kill", node)
        require(lab.d.state(node) == "exited", "former primary was not stopped")
        lab.log("demoted standby retained an unsynchronized local slot", standby=node)
        reclone(lab, node, leader, timeline)


def network_partition(lab, leader, previous):
    """Disconnect the old primary's only interface, observing it via local docker exec."""
    refresh_stale_slot(lab, leader, previous)
    # A fast PostgreSQL shutdown can outlast the lease when disconnected
    # WAL senders are still exiting. In strict synchronous mode Patroni can
    # bound primary shutdown. Do not apply this to graceful maintenance.
    stop_limit = 3
    result = lab.api(leader, "config", "PATCH", {"primary_stop_timeout": stop_limit})
    require(result is not None, "failed to bound primary shutdown before network isolation")

    def applied():
        for node in NODES:
            settings = json.loads(lab.api(node, "config") or "{}")
            if settings.get("primary_stop_timeout") != stop_limit or settings.get("ttl") != TTL:
                return False
            require(settings.get("synchronous_mode") and settings.get("synchronous_mode_strict"),
                    "bounded shutdown requires strict synchronous mode")
        return True

    wait("Patroni primary shutdown bound applied to all members", applied)
    target = wait("synchronous candidate for the partition", lambda: lab.sync(leader))
    lab.await_slots(leader, [target])
    require(lab.stable(leader) and lab.sync(leader) == target and lab.majority(3),
            "partition preconditions changed")
    lab.write("writer-a", "before network isolation")
    wait("partition candidate caught up", lambda: lab.replicated([target]))
    survivors = tuple(n for n in NODES if n != leader)
    started = time.monotonic()
    lab.d.isolate(leader)
    demotion = None
    state = None

    def takeover():
        nonlocal demotion, state
        old = isolated_role(lab, leader)
        members = {n: lab.role(n) for n in survivors}
        current = [n for n, role in members.items() if role == "primary"]
        require(not current or current == [target], "unexpected primary during partition")
        require(not current or demotion is not None, "promotion without an earlier observed demotion")
        require(demotion is None or old != "primary", "isolated primary became writable again")
        if old in ("replica", "stopped") and demotion is None:
            state = old
            demotion = round((time.monotonic() - started) * 1000)
        return current and old in ("replica", "stopped") and lab.lock() == target

    wait("safe takeover during network isolation", takeover, limit=105, interval=0.3)
    promoted = round((time.monotonic() - started) * 1000)
    wait("remaining synchronous standby and write routes", lambda: lab.sync(target) and lab.routes(target))
    lab.write("writer-b", "network isolation")
    wait("original tokens after network isolation", lab.auth, limit=75)
    recovered = round((time.monotonic() - started) * 1000)
    require(recovered <= 300000, "partition recovery exceeded the lab's five-minute target")
    require(isolated_role(lab, leader) in ("replica", "stopped"), "isolated PostgreSQL is not demoted")
    lab.log("old primary isolated from all peers while container remained running",
            stoppedNetwork=leader, demotionState=state, demotionObservedMs=demotion,
            ttlSeconds=TTL, primaryStopTimeoutSeconds=stop_limit,
            observedPromotionMs=promoted, promoted=target, firstWriteAndAuthMs=recovered,
            slotSyncedBefore=True)
    after = lab.evidence(target, "network partition takeover", survivors)
    require(after > previous, "network partition timeline did not advance")
    # Do not reconnect an isolated data directory after another timeline has
    # accepted writes. Stop the disconnected container, then replace it.
    lab.d.act("kill", leader)
    require(lab.d.state(leader) == "exited", "isolated database survived the stop")
    reclone(lab, leader, target, after)
    return target


def seat_outage(d, pg, etcd):
    """Drop a whole logical seat. Do not restore any component until B/C serve writes."""
    from scenarios import Lab
    lab = Lab(d, pg, etcd)
    lab.start()
    original = NODES[0]
    wait("initial primary", lambda: lab.stable(original))
    require(lab.api(original, "config", "PATCH", {
        "synchronous_mode": True, "synchronous_mode_strict": True,
        "synchronous_node_count": 1, "check_timeline": True,
        "maximum_lag_on_failover": 262144}) is not None, "strict sync configuration failed")
    wait("initial synchronous standby", lambda: lab.sync(original))
    lab.write(WRITERS[0], "before API interruption")
    before = lab.evidence(original, "initial primary and both routes")
    d.act("kill", "rest")
    require(d.state("rest") == "exited" and not lab.auth(), "API interruption not observed")
    lab.write(WRITERS[1], "during API interruption")
    require(lab.stable(original), "API loss changed the database leader")
    d.act("start", "rest")
    wait("API recovered with original identities", lab.auth)
    require(lab.evidence(original, "API restored without promotion") == before, "unexpected timeline")
    target = wait("synchronous successor", lambda: lab.sync(original))
    lab.await_slots(original, [target])
    wait("both peers replayed writes", lambda: lab.replicated(NODES[1:]))
    require(lab.majority(3) and lab.sync(original) == target, "seat outage preconditions changed")
    down = (original, DCS[0], WRITERS[0])
    started = time.monotonic()
    d.act("kill", *down)

    def ready():
        require(all(d.state(role) == "exited" for role in down), "failed seat reappeared")
        for node in NODES[1:]:
            if node != target:
                require(lab.role(node) != "primary", "unexpected successor")
        return (lab.majority() and lab.lock() == target and lab.role(target) == "primary"
                and lab.sync(target) and lab.routes(target, (WRITERS[1],)))
    wait("two surviving seats take over", ready, limit=120)
    lab.write(WRITERS[1], "full seat unavailable")
    wait("authenticated read without failed seat", lab.auth, limit=75)
    wait("two surviving copies", lambda: lab.replicated(NODES[1:]))
    require(ready(), "surviving route or quorum lost")
    lab.log("seat A unavailable through confirmed write and JWT reads", stopped=list(down),
            successor=target, elapsedMs=round((time.monotonic()-started)*1000))
    d.act("start", DCS[0], WRITERS[0])
    wait("restored voter", lambda: lab.majority(3))
    after = lab.evidence(target, "both routes after seat loss", NODES[1:])
    require(after > before, "new primary timeline did not advance")
    reclone(lab, original, target, after)
    lab.write(WRITERS[0], "restored route")
    require(lab.evidence(target, "recovered seat follows successor") == after, "unplanned failback")
    return lab.report
