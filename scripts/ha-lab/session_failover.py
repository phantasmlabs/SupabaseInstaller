"""Run the session fixture against a private Patroni cluster and its writer service."""
import json
import time

from accept import check_packages
from faults import crash
from fixture import NODES, dependencies, inputs
from scenarios import Lab, require, wait


def start_cluster(d, cache, assets, client_image, anon):
    pg, etcd = inputs(dependencies(cache))
    check_packages(d, pg, etcd)
    lab = Lab(d, pg, etcd, policy="strict_sync")
    lab.start()
    wait("three database roles", lambda: lab.stable("pg-a"))
    policy = json.loads(lab.api("pg-a", "config") or "{}")
    require(policy.get("synchronous_mode") and policy.get("synchronous_mode_strict")
            and policy.get("primary_stop_timeout") == 3, "rendered strict policy missing")
    wait("synchronous replication", lambda: lab.sync("pg-a"))
    lab.sql("pg-a", f"ALTER ROLE pgbouncer PASSWORD '{lab.password}';\n" +
            (assets / "setup.sql").read_text() + "\nNOTIFY pgrst, 'reload schema';")
    users = {key: {"id": user, "token": token}
             for key, user, token in zip("ab", lab.users, lab.tokens)}
    files = {"tmp/session.json": json.dumps(users).encode(),
             "tmp/client.cjs": (assets / "client.cjs").read_bytes(),
             "tmp/session.cjs": (assets / "session.cjs").read_bytes()}
    d.create("client", ["-e", "setInterval(()=>{},60000)"], files, image=client_image,
             env={"PGPASSWORD": lab.password, "ANON": anon(lab.jwt, "anon"), "REST_HOST": "rest"},
             entry="node", memory=256)
    return lab


# Hold both types of pool connection open on the actual primary. A separate
# read-only transaction for each makes loss observable without retrying a write.
PINS = (("pool-a", 5432), ("pool-b", 6543))


def pin(lab):
    for host, port in PINS:
        marker = "/tmp/lost-" + str(port)
        query = f"BEGIN READ ONLY; SELECT pg_sleep(180) /* pin{port} */; ROLLBACK;"
        lab.d.command("exec", "-d", lab.d.containers["probe"], "sh", "-ec",
                      f"psql -XqAtw -v ON_ERROR_STOP=1 -U postgres.lab -h {host} -p {port} "
                      f"-d postgres -c '{query}' >/dev/null 2>&1 || touch {marker}")
        wait("pinned transaction on " + host, lambda: lab.sql("pg-a",
             f"SELECT count(*) FROM pg_stat_activity WHERE pid<>pg_backend_pid() AND state='active' "
             f"AND query LIKE '%/* pin{port} */%' AND wait_event='PgSleep';") == "1", limit=12)
    require(all(lab.d.run("probe", "test", "!", "-e", "/tmp/lost-" + str(port), optional=True) is not None
                for _, port in PINS), "a pooled transaction failed before the fault")


def takeover(lab):
    old = NODES[0]
    lab.write("writer-a", "before pooled connection loss")
    timeline = lab.evidence(old, "pool and Realtime attached")
    lab.await_slots(old, [wait("synchronous standby", lambda: lab.sync(old))])
    pin(lab)
    started = time.monotonic()
    leader = crash(lab, old, timeline)
    for host, port in PINS:
        wait("old pooled connection lost on " + host, lambda: lab.d.run(
            "probe", "test", "-f", "/tmp/lost-" + str(port), optional=True) is not None, limit=15)
    require(leader != old and lab.stable(leader), "expected a healthy replacement primary")
    return leader, started


def realtime_generation(d, ident):
    require(d.containers.get("rt-a") == ident, "Realtime identity changed")
    fields = d.command("inspect", "--format",
                       "{{.HostConfig.RestartPolicy.Name}} {{.HostConfig.RestartPolicy.MaximumRetryCount}} "
                       "{{.State.Status}} {{.State.OOMKilled}} {{.RestartCount}}", ident).split()
    require(len(fields) == 5 and fields[:2] == ["on-failure", "20"]
            and fields[3] == "false" and fields[4].isdigit(), "unexpected Realtime policy or OOM")
    require(fields[2] in ("running", "restarting"), "Realtime automatic recovery stopped")
    return int(fields[4]) if fields[2] == "running" else None


def arm_realtime(d):
    # Only this run's singleton participates. No external runtime or Manager.
    ident = d.containers["rt-a"]
    d.command("update", "--restart=on-failure:20", ident)
    require(realtime_generation(d, ident) == 0, "Realtime restarted before injection")
    return ident


def observe_realtime(d, ident):
    # Read-only after the fault. A surviving process does not prove restart.
    count = wait("Docker to restart Realtime", lambda: realtime_generation(d, ident), limit=45)
    return {"action": "docker-on-failure", "retryLimit": 20, "restartCount": count,
            "sameContainer": True, "manualStart": False}


def resume_realtime(d, role):
    # A lost database can terminate the Realtime supervisor. Never create
    # a second singleton or start a process with an unknown previous state.
    state = d.state(role)
    if state == "running":
        return {"previousState": state, "action": "none"}
    require(state == "exited", "Realtime process state unknown")
    status = d.command("inspect", "--format", "{{.State.ExitCode}} {{.State.OOMKilled}}", d.containers[role])
    require(status == "1 false", "unrecognized Realtime exit or memory pressure")
    d.act("start", role)
    return {"previousState": state, "exitCode": 1, "action": "start-existing-container"}


def finish(lab, leader, started, realtime="rt-a"):
    wait("confirmed pool writes on primary and both standbys", lambda: all(
        lab.sql(n, "SELECT string_agg(id::text, ',' ORDER BY id) FROM public.receipts;", True) == "10,11,15,20,21"
        for n in NODES))
    require(lab.stable(leader) and lab.auth(), "role or identity changed while resubscribing")
    require(all(lab.d.state(role) == "running" for role in ("pool-a", "pool-b", realtime)),
            "a subscriber or pool container is unavailable after takeover")
    return {"initial": NODES[0], "current": leader, "pinnedTransactionsLost": [port for _, port in PINS],
            "receiptsOnAllMembers": [10, 11, 15, 20, 21], "writerHost": "writer",
            "samePoolAndRealtimeContainers": realtime == "rt-a", "verifiedIncludingRecloneMs": round((time.monotonic() - started) * 1000),
            "database": lab.report}


# Each prestarted application shares only its own seat's network namespace.
# No container gets a Docker socket. After losing its lease, exit permanently.
SUPERVISOR = """
until SEED_SELF_HOST=$(curl -fs --max-time 1 http://127.0.0.1:4999/); do sleep 0.4; done
export SEED_SELF_HOST
/app/run.sh /app/bin/server &
pid=$!
while kill -0 "$pid" 2>/dev/null; do
  curl -fs --max-time 1 http://127.0.0.1:4999/ >/dev/null || exit 0
  sleep .4
done
wait "$pid"
"""


def arm_seats(lab, image, values, joint=False):
    from pathlib import Path
    import re
    import runpy
    from scenarios import APK
    path = Path(__file__).resolve()
    source = path.parents[1] / "run-ha-realtime.py"
    product = runpy.run_path(str(source))
    d = lab.d
    files = {**lab.pg, "tmp/run-ha-realtime.py": source.read_bytes(),
             "tmp/gate.py": path.with_name("realtime_gate.py").read_bytes()}
    for name in NODES:
        letter = name[-1]
        gate = {"JOINT_GRANT": "1"} if joint else {"LAB_PASSWORD": lab.password}
        relay = d.create("rt-" + letter, APK + "exec python3 -I -B /tmp/gate.py", files,
                         env=dict(values, PG_SEAT=name, SCOPE=d.name, **gate), memory=144)
        args, env = product["app_args"]({"image": d.images[image]}, values, relay, False)
        args[args.index("--entrypoint") + 1] = "/bin/sh"
        ident = d.command("create", "--pull=never", "--restart=no", "--label", d.label, "--memory", "512m",
                          "--name", d.name + "-app-" + letter, *args[:-1], "-ec", SUPERVISOR, env=env)
        require(re.fullmatch("[a-f0-9]{64}", ident), "unexpected application identity")
        d.containers["app-" + letter] = ident
        d.act("start", "app-" + letter)
    return {role: ident for role, ident in d.containers.items() if role.startswith(("app-", "rt-"))}


def _check_processes(lab, leader, armed):
    d = lab.d
    require(set(armed) == {kind + seat for seat in "abc" for kind in ("rt-", "app-")}
            and len(set(armed.values())) == 6
            and all(d.containers.get(role) == ident for role, ident in armed.items()), "seat replaced")
    for seat in "abc":
        app = "app-" + seat
        old = (seat == "a" and leader != "pg-a") or (seat == "b" and leader is None)
        require(d.state(app) == ("exited" if old else "running"), "unexpected application state")
        for port in (4000, 4001, 4999, 5432):
            result = d.run("rt-" + seat, "python3", "-c",
                           "import socket; s=socket.socket(); s.settimeout(1); print(s.connect_ex(('127.0.0.1',"
                           + str(port) + ")))")
            require(result == ("0" if leader == "pg-" + seat else "111"), "unexpected Realtime port availability")


def check_joint(lab, armed, leader):
    require(leader in ("pg-a", "pg-b", "vacant", None), "unknown controller seat")
    _check_processes(lab, leader, armed)
    if leader == "pg-b":
        handoff = check_handoff(lab, leader)
        # The controller fixture independently validates SQL role privileges.
        handoff.pop("privilegedMembership")
        return handoff
    if leader is None:
        _check_journals(lab, "pg-b", revoked=True)
        return {"allClosed": True}
    expected = ["seed", "closed"] if leader == "vacant" else ["seed"]
    for node in NODES:
        records = _journal(lab, node)
        require([event for event, _ in records] == (expected if node == "pg-a" else []),
                "unexpected activation before takeover")
    return {"active": "rt-a" if leader == "pg-a" else None}


def check_seats(lab, leader, armed):
    _check_processes(lab, leader, armed)
    require(lab.lock() == leader and lab.role(leader) == "primary", "no authoritative writer")
    require(lab.sql(leader, "SELECT rolcanlogin AND rolreplication AND NOT EXISTS ("
                    "SELECT FROM pg_roles privileged WHERE pg_has_role('ha_realtime', privileged.oid, 'MEMBER') "
                    "AND (privileged.rolsuper OR privileged.rolcreatedb OR privileged.rolcreaterole OR privileged.rolbypassrls)) "
                    "FROM pg_roles WHERE rolname='ha_realtime';") == "t", "unexpected Realtime privileges")
    owners = []
    for seat in "abc":
        count = lab.sql("pg-" + seat, "SELECT count(*) FROM pg_locks WHERE locktype='advisory' "
                        "AND classid=1208026154 AND objid=1 AND objsubid=2 AND granted;")
        require(count in ("0", "1"), "multiple advisory lock owners")
        if count == "1":
            owners.append(seat)
    require(owners == [leader[-1]], "Realtime lock does not follow writer")
    return "rt-" + leader[-1]


def _journal(lab, node):
    journal = lab.d.run("rt-" + node[-1], "sh", "-ec", "if test -e /tmp/leases; then cat /tmp/leases; fi")
    rows = [line.split() for line in journal.splitlines()]
    require(all(len(row) == 2 and row[1].isdigit() for row in rows), "invalid Realtime lease journal")
    return rows


def _check_journals(lab, leader, revoked=False):
    events = {}
    for node in NODES:
        records = _journal(lab, node)
        expected = ["seed", "closed"] if node == NODES[0] else ["reuse"] if node == leader else []
        if revoked and node == leader:
            expected.append("closed")
        require([record[0] for record in records] == expected, "unexpected activation or reseed")
        if revoked and node == leader:
            require(int(records[0][1]) < int(records[1][1]), "invalid final revocation")
            records = records[:1]
        events.update({event: int(at) for event, at in records})
    require(events["seed"] < events["closed"] < events["reuse"], "old issuer still active at takeover")
    return events


def check_handoff(lab, leader):
    events = _check_journals(lab, leader)
    return {"exclusiveLease": True, "seedReused": True, "privilegedMembership": False,
            "inactivePortsRefused": [4000, 4001, 4999, 5432], "handoffGapMs": round(
        (events["reuse"] - events["closed"]) / 1_000_000)}
