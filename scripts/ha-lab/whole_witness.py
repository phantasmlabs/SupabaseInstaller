"""One-run lab witness. Inspect Docker and local SQL independently of the client network."""
import base64
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
from fixture import Docker, LABEL
from dcs_tls import DCSTLS
from scenarios import require, wait


def encode(raw):
    return base64.b64encode(raw).decode()


def send(obj):
    print(json.dumps(obj), flush=True)


def sql(d, seat, query):
    return d.run(seat, "psql", "-XAtqw", "-h", "127.0.0.1", "-U", "postgres", "-d", "postgres",
                 "-c", query, timeout=4, optional=True)


def leader(d, scope):
    key = encode(("/service/" + scope + "/leader").encode())
    raw = DCSTLS.request(d, "dcs-b", "v3/kv/range", {"key": key})
    require(raw, "no linearizable DCS read")
    reply = json.loads(raw)
    rows = reply.get("kvs", [])
    require(len(rows) <= 1, "multiple leaders")
    return int(reply["header"]["cluster_id"]), rows[0] if rows else None


def observe(d, ident):
    status = d.command("inspect", "--format", "{{.State.Running}} {{len .NetworkSettings.Networks}}", ident)
    require(status == "true 0", "old node not isolated")
    state = sql(d, "pg-a", "SELECT pg_is_in_recovery(),current_setting('transaction_read_only')")
    if state == "t|on":
        return "replica"
    if state is not None:
        return None
    check = """test ! -e /var/lib/postgresql/data/postmaster.pid
names=$(ps -o comm)
if printf '%s\\n' "$names" | grep -qx postgres; then exit 1; fi"""
    if d.run("pg-a", "sh", "-ec", check, optional=True) is not None:
        return "stopped"
    return None


def run(key):
    cfg = json.loads(input())
    scope = cfg["scope"]
    require(re.fullmatch(r"sbi-ha-[0-9a-f]{32}", scope), "invalid scope")
    d = Docker(scope)
    for role in ("pg-a", "pg-b", "probe"):
        ident = cfg[role]
        require(re.fullmatch("[0-9a-f]{64}", ident), "invalid ID")
        fmt = '{{.Name}} {{index .Config.Labels "' + LABEL + '"}}'
        require(d.command("inspect", "--format", fmt, ident) == "/"+scope+"-"+role+" "+scope, "wrong node")
        d.containers[role] = ident
    cluster, row = leader(d, scope)
    require(row and row["value"] == encode(b"pg-a"), "expected original leader")
    revision, lease = int(row["mod_revision"]), int(row["lease"])
    send({"armed": True, "revision": revision, "lease": lease})
    require(input() == "pin", "expected pin")
    require(leader(d, scope) == (cluster, row), "old term changed")
    # Pin only after B has replayed a stable flush position. Never move the
    # pinned position after isolation, even if replay subsequently advances.
    previous = None

    def synchronized_sample():
        nonlocal previous
        sample = sql(d, "pg-a", """SELECT system_identifier,timeline_id,pg_wal_lsn_diff(pg_current_wal_flush_lsn(),'0/0')
        FROM pg_control_system(),pg_control_checkpoint() WHERE NOT pg_is_in_recovery()
        AND pg_current_wal_insert_lsn()=pg_current_wal_flush_lsn()
        AND EXISTS(SELECT FROM pg_stat_replication WHERE application_name='pg-b' AND sync_state='sync'
        AND state='streaming' AND replay_lsn=pg_current_wal_flush_lsn())
        AND EXISTS(SELECT FROM public.events WHERE id=11)""")
        stable = sample and sample == previous
        previous = sample
        return sample if stable else None

    sample = wait("stable synchronized event", synchronized_sample, limit=20, interval=.5)
    require(leader(d, scope) == (cluster, row), "term changed during pin")
    system, timeline, flush = sample.split("|")
    send({"pinned": True, "flush": int(flush)})
    require(input() == "isolate", "expected partition")
    old = d.containers["pg-a"]
    state = wait("independent demotion", lambda: observe(d, old), limit=65, interval=.3)
    send({"demoted": state})


    def vacant():
        current, lock = leader(d, scope)
        require(current == cluster and lock in (None, row), "term changed before witness")
        return lock is None
    wait("DCS vacancy", vacant, limit=55)
    replay = sql(d, "pg-b", """SELECT pg_wal_lsn_diff(pg_last_wal_replay_lsn(),'0/0')
        FROM pg_control_system(),pg_control_checkpoint() WHERE pg_is_in_recovery()
        AND pg_get_wal_replay_pause_state()='not paused' AND system_identifier::text='%s'
        AND timeline_id=%d AND EXISTS(SELECT FROM public.events WHERE id=11)""" % (int(system), int(timeline)))
    require(replay, "missing eligible replica replay sample")
    require(int(replay) == int(flush) > 0, f"unsafe WAL position: pinned={flush} replay={replay}")
    require(observe(d, old), "old node demotion no longer confirmed")
    require(vacant(), "DCS no longer vacant")
    payload = dict(scope=scope, revision=revision, lease=lease, candidate="B",
                   isolated=True, flush=int(flush), replay=int(replay))
    raw = json.dumps(payload, separators=(",", ":")).encode()
    data = key.parent / "claim"
    data.write_bytes(raw)
    sig = subprocess.check_output(["openssl", "pkeyutl", "-sign", "-rawin", "-inkey", str(key), "-in", str(data)])
    # Publish directly to the power provider. No controller decision, DCS
    # write or writer grant passes through the fault injection process.
    receipt = dict(payload=encode(raw), signature=encode(sig), system=system, timeline=int(timeline), cluster=cluster)
    def publish(record):
        d.run("probe", "sh", "-ec", "umask 077; cat >/tmp/whole-fence.tmp; mv /tmp/whole-fence.tmp /tmp/whole-fence.json",
              payload=json.dumps(record).encode())

    if cfg.get("invalidFirst"):
        altered = bytes([sig[0] ^ 1]) + sig[1:]
        publish(dict(receipt, signature=encode(altered)))
        require(input() == "invalid", "expected signature fault")
        send({"invalidPublished": True})
        require(input() == "recover" and observe(d, old) and vacant(), "unsafe witness recovery")
        send({"rechecked": True})
    publish(receipt)
    require(input() == "receipt", "unexpected witness phase")
    send(receipt)
    require(input() == "verify" and observe(d, old), "old node returned")
    current, lock = leader(d, scope)
    require(current == cluster and lock and lock["value"] == encode(b"pg-b") and
            int(lock["mod_revision"]) > revision and int(lock["lease"]) != lease, "missing successor")
    send({"verified": True})


if __name__ == "__main__":
    # docker exec -i must never drain commands intended for the witness.
    sys.stdin = os.fdopen(os.dup(0), "r")
    with open(os.devnull, "r") as empty:
        os.dup2(empty.fileno(), 0)
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as work:
        key = Path(work) / "witness.key"
        subprocess.run(["openssl", "genpkey", "-algorithm", "ED25519", "-out", str(key)], check=True)
        pub = subprocess.check_output(["openssl", "pkey", "-in", str(key), "-pubout", "-outform", "DER"])
        send({"pub": encode(pub[-32:]), "pid": os.getpid()})
        run(key)
