"""Retire a provably detached pre-014 failed installation. Never replay its cleanup."""
import base64
from contextlib import closing
from datetime import datetime, timezone
import os
from pathlib import Path
import re
import shutil
import sqlite3
import stat
import tempfile
import time

from installer_host import (absent, archive_check, bound_process, command, decode, digest, encode, file_sha,
                            manager_environment,
                            need, publish, secret, sha, sync_dir, trusted, verify_kit)
from installer_recovery import stamp


PENDING = "status NOT IN ('SUCCEEDED','FAILED','ROLLED_BACK','CANCELLED')"
EVENT = "LEGACY_ROLLBACK_CLOSED"
REFERENCES = ("operation_steps", "operation_configurations", "operation_secrets",
              "configuration_reservations", "function_operations", "database_backups")


def expected_events(message):
    # This old CREATE path started rollback after a failed reconcile. A lost
    # cleanup acknowledgement cannot prove that any runtime was removed.
    events = [("OPERATION_QUEUED", {"status": "QUEUED"}),
              ("OPERATION_STARTED", {"status": "RUNNING"})]
    for step, progress in (("VALIDATE_PORTS", 5), ("GENERATE_SECRETS", 15), ("RECONCILE_RUNTIME", 35)):
        events.append(("STEP_STARTED", dict(step=step, progress=progress, status="RUNNING")))
        if progress != 35:
            events.append(("STEP_COMPLETED", dict(step=step, progress=progress, status="SUCCEEDED")))
    return events + [
        ("OPERATION_FAILED", dict(step="RECONCILE_RUNTIME", code="OPERATION_FAILED", message=message)),
        ("ROLLBACK_STARTED", dict(status="ROLLING_BACK"))]


def instant(value):
    # Preserve Go's nanosecond ordering, including variable-width fractions.
    match = re.fullmatch(r"(.*T\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z", value)
    need(match, "expected a UTC operation timestamp")
    return int(stamp(match[1]+"Z"))*10**9 + int((match[2] or "").ljust(9, "0"))


def read_events(db, key):
    return db.execute("""SELECT sequence,event_type,created_at,payload_json FROM operation_events
        WHERE operation_id=? ORDER BY sequence""", (key,)).fetchall()


def pending(db):
    return db.execute("""SELECT id,project_id,type,status,current_step,progress,error_code,error_message,
        created_at,started_at,finished_at,compensation_phase,compensation_idempotency_key
        FROM operations WHERE """ + PENDING + " ORDER BY created_at,id").fetchall()


def evidence(db, starts, *, isolated=False):
    """Single SQLite snapshot. Admit all records together or refuse the whole batch."""
    rows = pending(db)
    need(rows and db.in_transaction, "no pending history or missing read transaction")
    migrations = db.execute("SELECT version,applied_at FROM schema_migrations ORDER BY version").fetchall()
    need([v for v,_ in migrations] == [v for v in range(1,65) if v != 10],
         "history repair requires the original 064 migration sequence")
    dates = {v:instant(ts) for v,ts in migrations}
    need(dates[13] < dates[14] <= dates[17] <= dates[20] <= dates[64] <= time.time_ns(),
         "unverified deployment migration chronology")
    need(set(starts) == {"manager","provisioner"} and
         all(dates[20] < instant(t) <= time.time_ns() for t in starts.values()),
         "both Installer processes must have restarted since the binding migration")
    need(db.execute("PRAGMA foreign_key_check").fetchone() is None and
         db.execute("PRAGMA quick_check").fetchall() == [("ok",)], "invalid Manager catalog")
    markers = {r[0] for r in db.execute("""SELECT name FROM sqlite_schema WHERE name IN
        ('manager_upgrade_identity','manager_volume_identity','region_recovery_isolation')""")}
    need(markers == ({"region_recovery_isolation"} if isolated else set()),
         "unexpected Manager catalog identity")
    if isolated:
        need(db.execute("SELECT * FROM region_recovery_isolation").fetchall() == [(1,)],
             "restore is not isolated")
    triggers = db.execute("""SELECT name,sql FROM sqlite_schema WHERE type='trigger'
        AND lower(tbl_name) IN ('operations','operation_events')""").fetchall()
    need(len(triggers) == 1 and triggers[0][0] == "capture_operation_target" and
         triggers[0][1].startswith("CREATE TRIGGER capture_operation_target AFTER INSERT ON operations BEGIN"),
         "unexpected operation hooks")
    for table in ("project_configuration_leases", "managed_nodes", "ha_servers", "k3s_social_bindings"):
        need(not db.execute("SELECT 1 FROM "+table+" LIMIT 1").fetchone(),
             "history repair requires idle local Compose")
    admins = db.execute("SELECT id,created_at FROM admins").fetchall()
    projects = db.execute("""SELECT p.id,p.slug,p.created_at,p.config_revision,p.last_good_revision,
        d.mode,d.node_id,d.generation,c.config_json FROM projects p
        LEFT JOIN project_deployments d ON d.project_id=p.id
        LEFT JOIN project_configuration c ON c.project_id=p.id ORDER BY p.id""").fetchall()
    need(len(admins) == 1 and projects and all(
        p[5:8] == ("standalone","local",1) and p[3] == p[4] and p[3] > 0 and
        decode(p[8])["revision"] == p[3] for p in projects), "unverified local project or revision")
    boundary = min(dates[14], *(instant(p[2]) for p in projects))
    records = []
    for row in rows:
        key, message, created, started = row[0], row[7], row[8], row[9]
        need(isinstance(key,str) and re.fullmatch("[A-Za-z0-9_-]{24}", key) and
             row[1:7] == (None,"CREATE","ROLLING_BACK","RECONCILE_RUNTIME",35,"OPERATION_FAILED") and
             isinstance(message,str) and message.strip() and row[10:] == (None,"",""),
             "pending operation outside detached legacy CREATE history")
        targets = db.execute("""SELECT project_id,slug,mode,node_id,generation,node_generation
            FROM operation_targets WHERE operation_id=?""", (key,)).fetchall()
        need(targets == [(None,)*6], "missing target snapshot or retained deployment binding")
        for table in REFERENCES:
            need(not db.execute("SELECT 1 FROM "+table+" WHERE operation_id=?", (key,)).fetchone(),
                 "detached operation still owns work or a reservation")
        events = read_events(db, key)
        wanted = expected_events(message)
        need(len(events) == len(wanted) and (created,started) == (events[0][2],events[1][2]),
             "incomplete or inconsistent legacy event chain")
        previous = dates[13]
        for n, ((sequence,kind,at,raw), (event,payload)) in enumerate(zip(events,wanted), 1):
            when = instant(at)
            need(sequence == n and kind == event and encode(decode(raw)) == encode(payload) and
                 previous < when < boundary, "conflicting legacy rollback evidence")
            previous = when
        records.append(dict(id=sha(key.encode())[:12], failed=events[-2][2], last=events[-1][2],
                            proof=digest([row,targets,events])))
    return dict(records=records, catalog=digest([admins,projects,migrations,triggers]))


def close_batch(db, starts, expected, receipt, check):
    """Re-read under the writer lock. The only durable delta is two columns and one event per ID."""
    db.execute("BEGIN IMMEDIATE")
    try:
        need(evidence(db, starts) == expected, "history changed before repair")
        rows = pending(db)
        before = db.total_changes
        at = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00","Z")
        for row, record in zip(rows,expected["records"]):
            key = row[0]
            prior = read_events(db,key)
            payload = encode(dict(status="FAILED", rollbackOutcome="unknown", reason="detached_legacy_create",
                                  evidence=record["proof"], receipt=receipt)).decode()
            need(db.execute("""UPDATE operations SET status='FAILED',finished_at=? WHERE id=?
                AND project_id IS NULL AND status='ROLLING_BACK' AND finished_at IS NULL""",
                (at,key)).rowcount == 1, "legacy operation changed")
            db.execute("""INSERT INTO operation_events(operation_id,sequence,event_type,payload_json,created_at)
                VALUES(?,?,?,?,?)""", (key,10,EVENT,payload,at))
            need(read_events(db,key) == prior+[(10,EVENT,at,payload)], "history append mismatch")
        need(db.total_changes-before == len(rows)*2 and not pending(db) and
             db.execute("PRAGMA foreign_key_check").fetchone() is None, "unexpected repair delta")
        check()
        db.commit()
    except BaseException:
        db.rollback()
        raise
    return at


def db_identity(svc):
    from installer_upgrade import safe_db
    original = safe_db(svc.db)
    need(original.st_uid == 10001, "unexpected Manager owner")
    result = []
    for suffix in ("", "-wal", "-shm", ".worker.lock"):
        st = Path(str(svc.db)+suffix).lstat()
        need(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_uid == original.st_uid and
             not st.st_mode & 0o022, "unsafe live Manager catalog or sidecar")
        result.append([st.st_dev,st.st_ino,st.st_uid,st.st_mode])
    return result


def opened(path, writing=False):
    mode = "rw" if writing else "ro"
    db = sqlite3.connect(path.as_uri()+"?mode="+mode, uri=True, isolation_level=None, timeout=0)
    db.execute("PRAGMA foreign_keys=ON")
    if not writing:
        db.execute("PRAGMA query_only=ON")
    db.execute("BEGIN")
    return db


def snapshot(svc, starts, expected, pin):
    # This private, host-local preimage is for history repair only. It is
    # neither an escrowed master key nor proof of a business recovery point.
    folder = trusted("/var/backups",directory=True)/("sbi-history-"+pin)
    key = trusted("/var/lib",directory=True)/("sbi-history-"+pin+".key")
    need(absent(folder) and absent(key), "repair evidence already exists, inspect before retrying")
    size = svc.db.stat().st_size + Path(str(svc.db)+"-wal").stat().st_size
    for parent in (folder.parent, Path("/tmp")):
        need(shutil.disk_usage(parent).free >= size*4+(64<<20), "insufficient history backup space")
    folder.mkdir(mode=0o700)
    sync_dir(folder.parent)
    publish(key,base64.b64encode(os.urandom(32)))
    recovery = secret(key)
    dest = folder/"before.enc"
    master = svc.env["MASTER_ENCRYPTION_KEY"].encode()
    with archive_check(svc.host.kit,svc.db,dest,master,recovery) as (info,path):
        need(info["isolated"] is True and info["schemaVersion"] == 64 and
             info["unfinishedOperations"] == len(expected["records"]), "unexpected history backup")
        with closing(opened(path)) as copy:
            need(evidence(copy,starts,isolated=True) == expected, "restored history does not match")
    receipt = dict(action="repair-history", scope=pin, before=expected,
                   archive=file_sha(trusted(dest,private=True)), key=str(key), keySHA256=sha(recovery))
    publish(folder/"receipt.json",encode(receipt))
    return folder,receipt


def check_closure(old, live, before, receipt, at):
    """Only the two status columns and the exact closing event may differ."""
    rows = pending(old)
    need(rows and len(rows)==len(before["records"]) and not pending(live), "unexpected repair status")
    for row, record in zip(rows,before["records"]):
        key = row[0]
        current = live.execute("""SELECT id,project_id,type,status,current_step,progress,error_code,error_message,
            created_at,started_at,finished_at,compensation_phase,compensation_idempotency_key
            FROM operations WHERE id=?""",(key,)).fetchone()
        expected = row[:3]+("FAILED",)+row[4:10]+(at,)+row[11:]
        payload = encode(dict(status="FAILED",rollbackOutcome="unknown",reason="detached_legacy_create",
                              evidence=record["proof"],receipt=receipt)).decode()
        need(current==expected and instant(record["last"])<instant(at)<=time.time_ns() and
             read_events(live,key)==read_events(old,key)+[(10,EVENT,at,payload)],
             "historical operation or event chain changed")


def audit_escrow_source(svc, pin):
    """Corroboration before first custody. No exported key, proof or authorization."""
    need(isinstance(pin,str) and re.fullmatch("[a-f0-9]{64}",pin), "expected reviewed repair scope")
    svc.check(False,False)
    initial = svc.describe()
    files = db_identity(svc)
    starts = {k:v[1] for k,v in initial["services"].items()}
    folder = trusted(Path("/var/backups")/("sbi-history-"+pin),directory=True,private=True)
    key = Path("/var/lib")/("sbi-history-"+pin+".key")
    archive = trusted(folder/"before.enc",private=True)
    rec = decode(trusted(folder/"receipt.json",private=True).read_bytes())
    done = decode(trusted(folder/"verified.json",private=True).read_bytes())
    recovery = secret(key)
    need(not initial["candidate"] and rec==dict(action="repair-history",scope=pin,before=rec["before"],
         archive=file_sha(archive),key=str(key),keySHA256=sha(recovery)) and
         done==dict(repaired=len(rec["before"]["records"]),result="FAILED",rollbackOutcome="unknown",
                    at=done["at"],receipt=digest(rec),directory=str(folder),serviceSwitch=False) and
         recovery!=svc.env["MASTER_ENCRYPTION_KEY"].encode(),"repair receipt or archive changed")
    need(any(line.split()[4]=="/run" and " - tmpfs " in line
             for line in Path("/proc/self/mountinfo").read_text().splitlines()),
         "expected private temporary recovery on /run tmpfs")
    manager = svc.host.kit/"bin/manager"
    env = manager_environment(svc.env,svc.db)
    with tempfile.TemporaryDirectory(dir=trusted("/run",directory=True)) as tmp:
        isolated = Path(tmp)/"isolated"
        command([manager,"restore-control-plane",archive,isolated],"isolated historical recovery",
                env=env,data=recovery,timeout=300)
        path = trusted(isolated/"manager.db",private=True)
        with closing(opened(path)) as old, closing(opened(svc.db)) as current:
            need(evidence(old,starts,isolated=True)==rec["before"],"historical evidence changed")
            check_closure(old,current,rec["before"],done["receipt"],done["at"])
            command([manager,"audit-escrow-source",path],"historical and current credential verification",env=env)
    svc.check(False,False)
    need(files==db_identity(svc) and initial==svc.describe() and rec["archive"]==file_sha(archive) and
         rec["keySHA256"]==sha(secret(key)),"archive or service changed during escrow audit")
    return dict(authorized=False,escrowed=False,serviceSwitch=False,closures=done["repaired"],
                historicalCredentialsMatched=True,receipt=done["receipt"])


def history(svc, manifest, profile, *, approval=None, optional=False):
    """A separate, approval-bound maintenance step; it has no authority to switch services."""
    from installer_upgrade import safe_db, token
    safe_db(svc.db)
    if optional:
        with closing(opened(svc.db)) as db:
            if not db.execute("SELECT 1 FROM operations WHERE status='ROLLING_BACK' LIMIT 1").fetchone():
                return None
    svc.check(False,False)
    initial = svc.describe()
    need(not initial["candidate"], "cannot repair an upgraded Manager")
    starts = {name:service[1] for name,service in initial["services"].items()}
    files = db_identity(svc)
    with closing(opened(svc.db)) as db:
        expected = evidence(db,starts)
        selected = [row[0] for row in pending(db)]
    original = trusted(profile,private=True).read_bytes()
    doc = decode(original)
    need(doc.get("compose",doc) == svc.host.target, "Installer profile changed")
    scope = dict(action="repair-history", services=digest(initial), files=files,
                 profile=sha(original), release=manifest, machine=file_sha(Path("/etc/machine-id")),
                 history=expected)
    now = int(time.time())
    approved = token(scope,now,approval)
    pin = digest([scope,approved])
    need(svc.describe() == initial, "Installer changed while reading legacy history")
    if approval is None:
        return dict(action="repair-history", approval=approved, expires=now+600,
                    records=expected["records"], result="FAILED", rollbackOutcome="unknown",
                    serviceSwitch=False)

    def bound():
        current = svc.current()
        need(set(current) == set(starts) and all(
            [c["Id"],c["State"]["StartedAt"]] == initial["services"][name] and
            c["State"]["Status"] == "running" and not c["State"]["Paused"] and
            c["State"]["Health"]["Status"] == "healthy" for name,c in current.items()),
            "management service replaced or unhealthy")
        bound_process(svc.db,current["manager"]["State"]["Pid"])
        need(db_identity(svc) == files and trusted(profile,private=True).read_bytes() == original and
             svc.inputs.snapshot() == svc.inputs.before, "Installer inputs changed before history commit")
        token(scope,int(time.time()),approved)

    bound()
    with closing(opened(svc.db,writing=True)) as db:
        need(db.execute("PRAGMA journal_mode").fetchone() == ("wal",), "expected active Manager WAL")
        version = db.execute("PRAGMA data_version").fetchone()
        db.rollback()
        folder,receipt = snapshot(svc,starts,expected,pin)
        verify_kit(svc.host.kit,manifest)
        need(svc.describe() == initial and sha(secret(receipt["key"])) == receipt["keySHA256"] and
             file_sha(trusted(folder/"before.enc",private=True)) == receipt["archive"] and
             trusted(folder/"receipt.json",private=True).read_bytes() == encode(receipt),
             "catalog archive or service inputs changed")

        def recheck():
            need(db.execute("PRAGMA data_version").fetchone() == version, "catalog changed during backup")
            bound()

        at = close_batch(db,starts,expected,digest(receipt),recheck)
    with closing(opened(svc.db)) as check:
        verified = check.execute("""SELECT o.id FROM operations o JOIN operation_events e ON e.operation_id=o.id
            WHERE o.status='FAILED' AND o.finished_at=? AND e.created_at=? AND e.event_type=?
            AND e.sequence=10 AND json_extract(e.payload_json,'$.receipt')=?""",
            (at,at,EVENT,digest(receipt))).fetchall()
        need(not pending(check) and sorted(k for k, in verified) == sorted(selected),
             "check committed repair before continuing")
    svc.check(False,False)
    need(svc.describe() == initial, "service changed after history repair")
    result = dict(repaired=len(verified), result="FAILED",rollbackOutcome="unknown",
                  at=at,receipt=digest(receipt),directory=str(folder),serviceSwitch=False)
    publish(folder/"verified.json",encode(result))
    return result
