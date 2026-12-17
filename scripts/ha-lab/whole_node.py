"""One disposable three-node partition with prestarted Patroni, Agents and Realtime."""
import argparse
import base64
import json
import os
from pathlib import Path
import secrets
import select
import signal
import subprocess
import sys
import time
from contextlib import contextmanager

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from fixture import Docker, dependencies, inputs
from scenarios import require, wait
from whole_agent import WholeAgents
from whole_cluster import certificates, start_cluster
from whole_pg import WholePG
from whole_realtime import WholeRealtime, IMAGES


@contextmanager
def witness(d, invalid_first):
    with subprocess.Popen([sys.executable, "-I", "-B", str(HERE / "whole_witness.py")],
                          text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as child:
        def exchange(message=None, timeout=75):
            if message is not None:
                print(message, file=child.stdin, flush=True)
            require(select.select([child.stdout], [], [], timeout)[0], "witness timeout")
            line = child.stdout.readline()
            require(line, "independent witness refused")
            return json.loads(line)
        try:
            public = exchange()
            binding = {role: d.containers[role] for role in ("pg-a", "pg-b", "probe")}
            term = exchange(json.dumps(dict(binding, scope=d.name, invalidFirst=invalid_first)))
            require(term["armed"], "witness not armed")
            yield base64.b64decode(public["pub"], validate=True), term, exchange
        finally:
            child.stdin.close()
            if child.poll() is None:
                try:
                    child.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    child.terminate()


def exercise(d, cache, invalid_first=False):
    pg, etcd = inputs(dependencies(cache))
    certs = certificates(d.name)
    lab = start_cluster(d, pg, etcd)
    rt = WholeRealtime(d, pg)
    db = WholePG(lab, certs, rt.bootstrap())
    db.start()
    agents = WholeAgents(lab)
    with witness(d, invalid_first) as (pub, term, exchange):
        prev = agents.start(pub)
        require(prev["Revision"] == term["revision"] and prev["Lease"] == term["lease"], "term mismatch")
        agents.resident()
        rt.start(certs["pg-a"]["ca.crt"])
        pids = db.check()
        agents.peer("before", {})
        require(lab.majority(3) and lab.lock() == "pg-a", "unexpected leader before partition")
        pin = exchange("pin")
        require(pin["pinned"], "not ready for fault")
        lab.log("A delivered event 11, all three Agents and Patroni daemons ready, witness armed")
        started = time.monotonic()

        def elapsed():
            return round((time.monotonic() - started) * 1000)

        d.isolate("pg-a")
        print("Old leader isolated", flush=True)
        demoted = exchange("isolate")
        lab.log("witness confirmed old primary demotion", state=demoted["demoted"], elapsedMs=elapsed())
        rt.disconnected()
        require(d.run("pg-a", "readlink", f"/proc/{agents.pids['pg-a']}/exe") == "/tmp/whole-agent",
                "old Agent exited during partition")
        if invalid_first:
            require(exchange("invalid")["invalidPublished"], "signature fault not applied")
            wait("rejected witness signature", lambda: "invalid witness signature rejected" in
                 (d.run("probe", "cat", "/tmp/agent-probe/fence.log", optional=True) or ""), limit=15)
            rt.check_vacant()
            for suffix in ("/service/" + d.name + "/leader",
                           f"/supabase-manager/failover/{d.name}/{prev['Revision']}"):
                key = base64.b64encode(suffix.encode()).decode()
                reply = json.loads(lab.dcs_request("dcs-b", "v3/kv/range", {"key": key}))
                require(int(reply["header"]["cluster_id"]) == prev["Cluster"] and not reply.get("kvs"),
                        "unexpected election or reservation without valid witness")
            for node in ("pg-b", "pg-c"):
                require(lab.role(node) == "replica" and d.run(node, "test", "!", "-e",
                        "/tmp/whole-state/writer-grant.json", optional=True) is not None,
                        "premature promotion or grant")
            lab.log("bad witness signature rejected, no reservation, primary or grant", elapsedMs=elapsed())
            require(exchange("recover")["rechecked"], "witness did not recheck isolation")
        signed = exchange("receipt")
        claim = json.loads(base64.b64decode(signed["payload"], validate=True))
        require(claim["flush"] == pin["flush"] and claim["isolated"] and claim["replay"] == claim["flush"]
                and claim["revision"] == prev["Revision"] and claim["lease"] == prev["Lease"]
                and signed["cluster"] == prev["Cluster"] and signed["system"] == prev["SystemID"]
                and signed["timeline"] == prev["Timeline"] and claim["candidate"] == "B"
                and claim["scope"] == d.name, "witness binding mismatch")
        db.promoted(prev["Revision"])
        require(exchange("verify")["verified"] and db.check() == pids, "daemon restart or invalid handoff")
        lab.log("same B daemon promoted after witnessed isolation", elapsedMs=elapsed(),
                flush=claim["flush"], replay=claim["replay"], reservation=db.reserved)
        agents.received()
        lab.log("B Agent opened for signed term", previousTimeline=prev["Timeline"],
                timeline=agents.current["Timeline"], elapsedMs=elapsed())
        rt.takeover()
        lab.log("B delivered event 21 after gap recovery", elapsedMs=elapsed())
    db.rejoin()
    wait("rejoined A caught up", lambda: lab.sql("pg-a", """
        SELECT pg_is_in_recovery() AND array_agg(id ORDER BY id)=ARRAY[10,11,15,20,21] FROM public.events
    """, True) == "t")
    replacement = agents.rejoined()
    rt.check_rejoined()
    require(d.run("client", "test", "!", "-e", "/tmp/b.json", optional=True) is not None,
            "B subscription ended during rejoin")
    agents.stop()
    rt.finish()
    evidence = agents.verify()
    require(lab.lock() == "pg-b" and lab.role("pg-b") == "primary", "grant expiry disrupted Patroni")
    for role in ("pg-b", "pg-c"):
        require(int(d.command("inspect", "--format", "{{.State.Pid}}", d.containers[role])) == pids[role],
                "surviving Patroni restarted")
    return dict(scope=d.name, observations=lab.report["observations"], realtime=rt.report,
                agents=evidence, witness=demoted, rejoinedReadOnly=True, replacement=replacement)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--cache", type=Path, required=True)
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--invalid-witness-first", action="store_true",
                        help="inject a bad signature and verify denial before restoring valid evidence")
    opts = parser.parse_args()
    if opts.report.exists() or opts.report.is_symlink() or not opts.report.parent.is_dir():
        parser.error("provide a new report path")
    os.umask(0o077)
    d = Docker("sbi-ha-" + secrets.token_hex(16), IMAGES)
    d.verify()
    print("Whole-node lab", d.name, flush=True)
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        result = exercise(d, opts.cache, opts.invalid_witness_first)
    except Exception:
        for role, path in (("probe", "/tmp/controller.log"), ("probe", "/tmp/agent-probe/fence.log"),
                           ("pg-b", "/tmp/sample.log"), ("pg-c", "/tmp/sample.log")):
            if role in d.containers:
                log = d.run(role, "tail", "-8", path, optional=True)
                if log:
                    print(role, log[:700], file=sys.stderr)
        raise
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        try:
            for seat in "abc":
                if "app-" + seat in d.containers:
                    d.discard("app-" + seat)
        finally:
            d.cleanup()
    with opts.report.open("x") as out:
        json.dump(dict(result, cleaned=True), out, indent=2)
        out.write("\n")


if __name__ == "__main__":
    main()
