"""Disposable offline election using the pinned Patroni/etcd lab."""
import base64
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import textwrap
import sys
import time

HERE = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(HERE.parents[1] / "scripts/ha-lab"))
from fixture import Docker, dependencies, inputs
from scenarios import Lab, topology, wait, require
from dcs_tls import DCSTLS, CLIENT


def enc(value):
    return base64.b64encode(value.encode()).decode()


class ElectionDocker(Docker):
    """Give the candidate the same TLS and configuration paths as the Agent."""

    def create(self, role, script, files=None, *args, **kwargs):
        if role in ("pg-b", "pg-c") or role == "pg-a" and "retired-a" in self.containers:
            files = dict(files)
            with tempfile.TemporaryDirectory() as tmp:
                key, crt = Path(tmp) / "pg.key", Path(tmp) / "pg.crt"
                subprocess.run(["openssl", "req", "-new", "-x509", "-newkey", "rsa:2048",
                                "-nodes", "-days", "1", "-subj", "/CN=" + role,
                                "-addext", "subjectAltName=DNS:" + role, "-keyout", key, "-out", crt],
                               check=True, stderr=subprocess.DEVNULL)
                # Replacement A must verify both previously created peers by SAN.
                self.pg_trust = getattr(self, "pg_trust", b"") + crt.read_bytes()
                files["opt/lab/tls/pg-ca.crt"] = self.pg_trust
                files["opt/lab/tls/pg-server.crt"] = crt.read_bytes()
                files["opt/lab/tls/pg.key"] = key.read_bytes()
            cfg = json.loads(files.pop("opt/lab/patroni.json"))
            cert = "/run/supabase-ha/tls/pg-server.crt"
            keyfile = "/run/supabase-ha/tls/pg.key"
            cfg["restapi"].update(certfile=cert, keyfile=keyfile)
            cfg["postgresql"]["parameters"].update(ssl="on", ssl_cert_file=cert, ssl_key_file=keyfile)
            files["run/supabase-ha/patroni.json"] = json.dumps(cfg).encode()
            script = """chown postgres:postgres /run/supabase-ha
ln -s /opt/lab/tls /run/supabase-ha/tls
""" + script.replace("/opt/lab/patroni.json", "/run/supabase-ha/patroni.json")
        return super().create(role, script, files, *args, **kwargs)


def exercise(cache, policy):
    pg, etcd = inputs(dependencies(cache))
    d = ElectionDocker("sbi-ha-" + secrets.token_hex(16))
    d.verify()
    lab = Lab(d, pg, etcd, policy)
    lab._manifest = topology(d.name, policy, dcs_tls=True)
    lab.dcs_tls = DCSTLS(d.name)
    for m in lab.manifest["members"][1:]:
        m["patroni"]["tags"] = {"nofailover": True, "noloadbalance": True}
    key = enc("/service/" + d.name + "/leader")

    def current():
        return json.loads(lab.dcs_request("dcs-a", "v3/kv/range", {"key": key}))

    try:
        lab.start_database(logical=False)
        strict = policy == "strict_sync"
        observe = "\n".join((HERE / file).read_text() for file in ("rest.py", "quorum.py", "leadership.py"))

        def verify_writer(alias, boot):
            diagnostic = """import traceback
try:
    exec(%r)
except BaseException as exc:
    print("observation rejected", type(exc).__name__, [f.lineno for f in traceback.extract_tb(exc.__traceback__)])
""" % observe
            result = d.run(alias, "python3", "-c", diagnostic, lab.system, alias, d.name, policy,
                           *(("live", str(boot)) if alias == "pg-a" else ()))
            require(not result.startswith("observation rejected"), result)
            observed = json.loads(result)
            row, = current()["kvs"]
            require(observed["revision"] == int(row["create_revision"]) and observed["lease"] == int(row["lease"])
                    and row["value"] == enc(alias), "writer observation disagrees with Patroni")

        # pg_stat_replication can become synchronous before Patroni publishes
        # its assignment. Do not inject the failure during that transition.
        def confirmed_sync(leader):
            seat = lab.sync(leader)
            if not seat:
                return None
            reply = json.loads(lab.dcs_request("dcs-a", "v3/kv/range", {
                "key": enc("/service/" + d.name + "/sync")}))
            if not reply.get("kvs"):
                return None
            state = json.loads(base64.b64decode(reply["kvs"][0]["value"]))
            if state.get("leader") == leader and state.get("sync_standby") == seat and not state.get("quorum"):
                return seat
            return None

        def member_a():
            reply = json.loads(lab.dcs_request("dcs-a", "v3/kv/range", {
                "key": enc("/service/" + d.name + "/members/pg-a")}))
            return reply["kvs"][0] if reply.get("kvs") else None

        def switch(leader, preferred):
            candidate = wait("synchronous standby confirmed by SQL and etcd", lambda: confirmed_sync(leader)) if strict else preferred
            other, = sorted({"pg-a", "pg-b", "pg-c"} - {leader, candidate})
            require(lab.streaming(leader, 2), "two standbys required before lease loss")
            source_timeline = int(lab.sql(leader, "SELECT left(pg_walfile_name(pg_current_wal_lsn()),8)"), 16)
            status_script = (HERE / "rest.py").read_text() + """
status = json.loads(rest("/patroni"))
print(json.dumps([status["role"], status["timeline"]]))
"""

            last_status = []

            def aligned():
                role, timeline = json.loads(d.run(candidate, "python3", "-c", status_script, "status", candidate))
                checkpoint = lab.sql(candidate, "SELECT timeline_id FROM pg_control_checkpoint()", True)
                sample = (candidate, role, timeline, checkpoint, source_timeline)
                if not last_status or sample != last_status[-1]:
                    lab.log("candidate, role, Patroni, SQL, source: " + str(sample))
                    last_status.append(sample)
                return role == "replica" and timeline == source_timeline and checkpoint == str(source_timeline)

            # Patroni can still be advertising the original timeline after a
            # follow operation, even when both WAL receivers are streaming.
            wait("SQL and Patroni candidate timeline", aligned, limit=30)
            pinned = None
            if candidate == "pg-a":
                pinned = member_a()
                require(pinned and int(pinned["lease"]) > 0, "replacement member unavailable")
                require(d.state("retired-a") == "exited", "original A running")
            seat = candidate[-1].upper()
            initial = current()
            previous = int(initial["kvs"][0]["create_revision"])
            require(initial["kvs"][0]["value"] == enc(leader), "unexpected initial leader")
            d.act("stop", leader)
            require(d.state(leader) == "exited", "primary not stopped")
            gone = wait("vacancy", lambda: (lambda v: v if not v.get("kvs") else None)(current()))
            deleted = int(gone["header"]["revision"])
            while deleted > previous:
                prior = json.loads(lab.dcs_request("dcs-a", "v3/kv/range", {"key": key, "revision": str(deleted-1)}))
                if prior.get("kvs"):
                    require(int(prior["kvs"][0]["create_revision"]) == previous, "unexpected election")
                    break
                deleted -= 1
            if strict:
                sync = json.loads(lab.dcs_request("dcs-a", "v3/kv/range", {
                    "key": enc("/service/" + d.name + "/sync"), "revision": str(deleted - 1)}))
                record = json.loads(base64.b64decode(sync["kvs"][0]["value"]))
                require(record["leader"] == leader and record["sync_standby"] == candidate,
                        f"synchronous assignment changed before lease loss: {candidate} -> {record.get('sync_standby')}")

            def replay():
                return lab.sql(candidate, """
                    SELECT timeline_id,pg_last_wal_replay_lsn()-'0/0'::pg_lsn,
                           (extract(epoch FROM pg_postmaster_start_time())*1000000)::bigint
                    FROM pg_control_checkpoint() WHERE pg_is_in_recovery()
                    AND pg_last_wal_replay_lsn() >= pg_last_wal_receive_lsn()""", True)

            before = wait("candidate replay", replay, limit=10)
            time.sleep(.3)
            require(before == replay(), "candidate changed before reservation")
            timeline, lsn, boot = map(int, before.split("|"))
            require(timeline == source_timeline, "candidate left source timeline")
            wait("candidate timeline after lease loss", aligned, limit=10)
            marker = enc("/supabase-manager/failover/" + d.name + "/" + str(previous))
            txn = {"compare": [{"key": k, "target": "VERSION", "result": "EQUAL", "version": "0"}
                               for k in (marker, key)],
                   "success": [{"request_put": {"key": marker, "value": enc(seat + ":" + str(deleted))}}]}
            grant = json.loads(d.run("probe", "curl", "-fsS", "--max-time", "3", *CLIENT,
                                     "https://dcs-a:2379/v3/kv/txn", "-d", json.dumps(txn)))
            require(grant["succeeded"], "reservation rejected")
            ticket = dict(seat=seat, system=lab.system, scope=d.name, timeline=timeline, boot=boot, lsn=lsn,
                          reserved=int(grant["header"]["revision"]), cluster=int(grant["header"]["cluster_id"]),
                          previous=previous, deleted=deleted, strict=strict, until=time.time_ns()+10_000_000_000)
            if pinned:
                ticket.update(rejoined=True, joined_revision=joined_revision, member_created=int(pinned["create_revision"]),
                              member_lease=int(pinned["lease"]))
            script = (HERE / "rest.py").read_text() + "\n" + (HERE / "quorum.py").read_text() + "\n"
            script += "REPLICA_QUERY=" + repr((HERE / "failover_replica.sql").read_text()) + "\n"
            script += "GUARD=" + repr((HERE / "promotion_local_guard.py").read_text()) + "\n"
            script += (HERE / "promotion_local.py").read_text()
            diagnostic = textwrap.dedent("""
    import traceback
    try:
        exec(compile(%r,"election","exec"))
    except BaseException as e:
        print("script rejected", type(e).__name__, [f.lineno for f in traceback.extract_tb(e.__traceback__)])
        for row in globals().get("cluster", {}).get("members", []):
            print("cluster sample", [row.get(k) for k in ("name", "role", "state", "timeline")])
    """) % script
            result = d.run(candidate, "python3", "-c", diagnostic, json.dumps(ticket), candidate, timeout=15)
            if result.startswith("script rejected"):
                print(result, "expected timeline", timeline, "observed",
                      d.run(candidate, "python3", "-c", status_script, "status", candidate), flush=True)
                # An ambiguous outcome remains failed even when the member
                # eventually becomes primary. Never retry a submitted grant.
                print("replication", lab.sql(candidate, """
                    SELECT application_name, state, sync_state FROM pg_stat_replication
                    WHERE application_name IN ('pg-a', 'pg-b', 'pg-c')
                """, True), "receiver", lab.sql(other, """
                    SELECT sender_host, status, received_tli FROM pg_stat_wal_receiver
                """, True), flush=True)
            require(result == "promoted" and current()["kvs"][0]["value"] == enc(candidate), "no authenticated successor")
            require(lab.sql(candidate, "SELECT NOT pg_is_in_recovery()") == "t", "still in recovery")
            require(lab.sql(other, "SELECT pg_is_in_recovery()") == "t", "second primary")
            require(d.state(leader) == "exited", "former leader restarted")
            require(int(current()["kvs"][0]["create_revision"]) > ticket["reserved"],
                    "leader acquisition predates reservation")
            require(int(lab.sql(candidate, "SELECT left(pg_walfile_name(pg_current_wal_lsn()),8)"), 16) > timeline,
                    "timeline did not advance")
            verify_writer(candidate, boot)
            lab.log(policy + " Patroni pre_promote elected only " + candidate)
            return candidate

        leader = switch("pg-a", "pg-b")
        original = (lab.data["pg-a"], lab.custom["pg-a"])
        # Keep the exact original container stopped and retain both of its disks.
        d.command("rename", d.containers["pg-a"], d.name + "-retired-a")
        d.containers["retired-a"] = d.containers.pop("pg-a")
        wait("former A member lease expiry", lambda: not member_a())
        cfg = lab.manifest["members"][0]["patroni"]
        cfg["tags"] = {"nofailover": True, "noloadbalance": True}
        cfg["postgresql"]["pre_promote"] = "/bin/false"
        lab.member("pg-a", source=leader, replacement=True, logical=False)
        require(all(old != new and d.owned_volume(old) and d.owned_volume(new)
                    for old, new in zip(original, (lab.data["pg-a"], lab.custom["pg-a"]))),
                "original disks reused")
        wait("both replicas streaming after A replacement", lambda: lab.streaming(leader, 2), limit=100)
        if strict:
            wait("second synchronous assignment", lambda: confirmed_sync(leader))
        lab.sql(leader, "CREATE TABLE public.p4_switch_probe(id integer PRIMARY KEY); "
                "INSERT INTO public.p4_switch_probe VALUES (1); CHECKPOINT;")
        probe = "SELECT count(*)=1 FROM public.p4_switch_probe WHERE id=1"
        peers = {"pg-a", "pg-b", "pg-c"} - {leader}
        wait("confirmed row on both standbys", lambda: all(lab.sql(n, probe, True) == "t" for n in peers))
        # pg_control_checkpoint on a surviving replica reflects the latest
        # restartpoint. Advance it after replaying the promoted writer's WAL.
        for peer in peers:
            lab.sql(peer, "CHECKPOINT;")
        joined_revision = int(current()["kvs"][0]["create_revision"])
        boot_query = "SELECT (extract(epoch FROM pg_postmaster_start_time())*1000000)::bigint"
        joined_boot = lab.sql("pg-a", boot_query, True)
        replacement = member_a()
        require(replacement and int(replacement["create_revision"]) > int(current()["kvs"][0]["create_revision"]),
                "replacement A is not a new member")
        lab.log("A rejoined read-only on fresh volumes")
        if os.environ.get("HA_REPLACEMENT_PROBE"):
            probe_script = """try:
    exec(%r)
except BaseException as e:
    import traceback
    print(type(e).__name__, [f.lineno for f in traceback.extract_tb(e.__traceback__)])
""" % os.environ["HA_REPLACEMENT_PROBE"]
            term = current()
            row, = term["kvs"]
            timeline = int(lab.sql(leader, "SELECT left(pg_walfile_name(pg_current_wal_lsn()),8)"), 16)

            def eligible():
                value = d.run("pg-a", "python3", "-I", "-B", "-c", probe_script,
                                    lab.system, "pg-a", d.name, leader, str(timeline),
                                    str(term["header"]["cluster_id"]), row["create_revision"], row["lease"],
                                    policy, replacement["lease"], replacement["create_revision"]).strip()
                if not value.isdigit():
                    lab.log("eligibility pending: " + value)
                    return False
                barrier = int(value)
                return barrier > 0 and lab.sql("pg-a", "SELECT pg_last_wal_replay_lsn()-'0/0'::pg_lsn >= " +
                                               str(barrier), True) == "t"

            wait("replacement eligibility and WAL replay", eligible, limit=60)
        winner = switch(leader, "pg-a")
        require(d.state("retired-a") == "exited", "original A not isolated")
        if strict:
            wait("second successor acknowledgment", lambda: confirmed_sync(winner))
        require(lab.sql(winner, probe) == "t", "acknowledged write lost")
        lab.sql(winner, "INSERT INTO public.p4_switch_probe VALUES (2)")
        check = "SELECT array_agg(id ORDER BY id)=ARRAY[1,2] FROM public.p4_switch_probe"
        wait("both writes replayed", lambda: all(lab.sql(n, check, True) == "t" for n in peers))
        if winner != "pg-a":
            timeline = int(lab.sql(winner, "SELECT left(pg_walfile_name(pg_current_wal_lsn()),8)"), 16)

            def follows_winner():
                member = member_a()
                require(member and all(member[k] == replacement[k] for k in ("create_revision", "lease")),
                        "replacement registration changed")
                status = json.loads(base64.b64decode(member["value"]))
                return status.get("timeline") == timeline and status.get("role") == "replica"

            wait("surviving replacement on successor timeline", follows_winner, limit=30)
            require(lab.sql("pg-a", boot_query, True) == joined_boot, "replacement postmaster changed")
            lab.log("replacement A followed " + winner + " with its original lease and boot")
        lab.log(policy + " two promotions, both writes replayed, original A still stopped")
    finally:
        d.cleanup()


if __name__ == "__main__":
    exercise(Path(sys.argv[1]), sys.argv[2])
