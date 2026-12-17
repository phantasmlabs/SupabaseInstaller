#!/usr/bin/python3 -I
"""Independent regional write authority for dedicated EC2 hosts and AWS S3 users."""
import fcntl
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import sqlite3
import stat
import subprocess
import sys

BASE = Path(__file__).resolve().parent
CONFIG = Path("/etc/supabase-ha-guard")
STATE = Path("/var/lib/supabase-ha-guard")
POLICY = "SupabaseHARegionReadOnly"
DENY = {"Version": "2012-10-17", "Statement": [
    {"Effect": "Deny", "NotAction": ["s3:GetObject", "s3:ListBucket", "s3:GetBucketLocation"], "Resource": "*"}]}
IDENTITY = ("projectId", "systemId", "origin", "manifest", "destination", "catalog", "objects",
            "pgsodiumSHA256", "signingSHA256", "plan", "clone", "direction")


def check(ok):
    if not ok:
        raise ValueError("invalid authority or inconsistent evidence")


def unique(items):
    check(len(dict(items)) == len(items))
    return dict(items)


def encode(x):
    return json.dumps(x, separators=(",", ":"), sort_keys=True, allow_nan=False).encode()


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def private(p, directory=False):
    st = p.lstat()
    check(p.is_absolute() and p.resolve(strict=True) == p and st.st_uid == os.geteuid()
          and not st.st_mode & 0o077 and (stat.S_ISDIR(st.st_mode) if directory else
          stat.S_ISREG(st.st_mode) and st.st_nlink == 1))


def read(path, limit=65536):
    p = Path(path)
    private(p)
    check(p.stat().st_size <= limit)
    return p.read_bytes()


def parse(raw):
    return json.loads(raw, object_pairs_hook=unique)


def storage_module():
    spec = importlib.util.spec_from_file_location("storage", BASE / "migrate-ha-storage.py")
    storage = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(storage)
    return storage


def live_term(cfg, req, api=None):
    spec = importlib.util.spec_from_file_location("regional_control", BASE / "ha-region-control.py")
    ctrl = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(ctrl)
    enrollment = cfg["control"]
    check(re.fullmatch("[1-9][0-9]{0,19}", req["term"]))
    ident = {k: enrollment[k] for k in ("controller", "witness", "clusterId", "rebuildSHA256")}
    ident.update(projectId=req["projectId"], systemId=req["systemId"], attempt=req["attempt"],
                 fence=req["fence"], manifestSHA256=req["manifest"])
    prefix = "/supabase/region/" + req["projectId"] + "/"
    owner, live = [ctrl.b64((prefix + key).encode()) for key in ("owner", "live")]
    body = {"compare": [dict(key=k, target="VALUE", result="EQUAL", value=ctrl.b64(encode(ident)))
                        for k in (owner, live)], "success": [{"request_range": {"key": owner}}]}
    result = (api or ctrl.rpc)(dict(cfg["lease"], clusterId=ident["clusterId"]), "kv/txn", body)
    check(result.get("succeeded") is True and
          result["responses"][0]["response_range"]["kvs"][0]["create_revision"] == req["term"])


def verify_election(cfg, req, api=None):
    spec = importlib.util.spec_from_file_location("regional_control", BASE / "ha-region-control.py")
    ctrl = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(ctrl)
    primary, epoch = req["primary"], req["writerEpoch"]
    check(primary in ("B", "C") and re.fullmatch("[1-9][0-9]{0,19}", epoch))
    ident = {k: cfg["control"][k] for k in ("controller", "witness", "clusterId", "rebuildSHA256")}
    ident.update(projectId=req["projectId"], systemId=req["systemId"], attempt=req["attempt"],
                 fence=req["fence"], manifestSHA256=req["manifest"])
    key = ctrl.b64(("/supabase/region/" + ident["projectId"] + "/election/" + ident["attempt"]).encode())
    row = (api or ctrl.rpc)(dict(cfg["lease"], clusterId=ident["clusterId"]), "kv/range", {"key": key})["kvs"][0]
    check(row["key"] == key and row["create_revision"] == epoch and
          row["value"] == ctrl.b64(encode(dict(identity=ident, primary=primary))))


def local_bindings(cfg, request):
    """Verify pinned regional application and recovery files without cloud access."""
    apps = BASE / "ha-region-apps.py"
    check(digest(apps.read_bytes()) == cfg["appsSHA256"])
    raw = read(cfg["appsConfig"])
    check(digest(raw) == cfg["appsConfigSHA256"])
    app = parse(raw)
    check(app["plan"] == request["plan"])
    endpoint = app["s3"]
    check(endpoint["kind"] == "s3" and endpoint["endpoint"] == "https://s3." + endpoint["region"] + ".amazonaws.com"
          and digest(encode(endpoint)) == request["destination"])
    raw = read(cfg["manifestFile"], 128 << 20)
    check(digest(raw) == request["manifest"])
    manifest = parse(raw)
    check(manifest["format"] == "ha-region-1" and manifest["catalog"] == request["catalog"]
          and manifest["tenant"] == endpoint["tenant"] and len(manifest["objects"]) == request["objects"]
          and all(manifest["database"][k] == request[k] for k in ("projectId", "systemId")))
    for key in ("pgsodium", "signing"):
        check(digest(read(cfg[key + "File"])) == request[key + "SHA256"])
    check(cfg["sourceUser"] != cfg["targetUser"])
    raw = read(app["release"], 1 << 20)
    check(digest(raw) == app["releaseSHA256"])
    env = parse(raw)["storage"]["environment"]
    key = env["AWS_ACCESS_KEY_ID"]
    check(cfg["targetObjectARN"] == "arn:aws:s3:::" + endpoint["bucket"] + "/" + endpoint["tenant"] + "/guard")
    return apps, app, manifest, key


class Cloud:
    def election(self):
        verify_election(self.cfg, self.req)

    def lease(self):
        live_term(self.cfg, self.req)

    def __init__(self, cfg, request, proof=False):
        import boto3
        from botocore.config import Config
        self.cfg = cfg
        self.req = request
        options = Config(connect_timeout=4, read_timeout=12, retries={"total_max_attempts": 2})
        session = boto3.Session(region_name=cfg["awsRegion"])
        check(session.client("sts", config=options).get_caller_identity()["Account"] == cfg["account"])
        self.ec2 = session.client("ec2", config=options)
        self.users = {}
        self.iam = session.client("iam", config=options)
        for side in (("source",) if proof else ("source", "target")):
            user = self.iam.get_user(UserName=cfg[side + "User"])["User"]
            self.users[side] = user["Arn"]
            check(user["UserId"] == cfg[side + "UserId"] and
                  any(t == {"Key": "SupabaseProject", "Value": request["projectId"]} for t in user["Tags"]))
        if proof:
            return
        self.apps, self.app, self.manifest, key = local_bindings(cfg, request)
        check(request["upstream"] == self.app["target"])
        check(any(x["AccessKeyId"] == key and x["Status"] == "Active"
                  for x in self.iam.list_access_keys(UserName=cfg["targetUser"])["AccessKeyMetadata"]))

    def instances(self, stop=False):
        ids = self.cfg["sourceInstances"]
        check(ids and len(ids) == len(set(ids)) and all(re.fullmatch("i-[a-f0-9]{17}", i) for i in ids))
        response = self.ec2.describe_instances(InstanceIds=ids)
        rows = [i for group in response["Reservations"] for i in group["Instances"]]
        check(sorted(i["InstanceId"] for i in rows) == sorted(ids))
        for row in rows:
            tags = {t["Key"]: t["Value"] for t in row["Tags"]}
            check(tags.get("SupabaseProject") == self.req["projectId"] and
                  tags.get("SupabaseFencePlan") == self.req["plan"] and
                  "aws:autoscaling:groupName" not in tags and row["RootDeviceType"] == "ebs"
                  and "InstanceLifecycle" not in row)
        if stop:
            active = [i["InstanceId"] for i in rows if i["State"]["Name"] == "running"]
            if active:
                self.ec2.stop_instances(InstanceIds=active)
            self.ec2.get_waiter("instance_stopped").wait(InstanceIds=ids, WaiterConfig={"Delay": 4, "MaxAttempts": 20})
            self.instances()
        else:
            check(all(i["State"]["Name"] == "stopped" for i in rows))

    def permission(self, side, opened=False, change=False):
        check(not opened or side == "target")
        user = self.cfg[side+"User"]
        args = dict(UserName=user, PolicyName=POLICY)
        try:
            existing = self.iam.get_user_policy(**args)["PolicyDocument"]
            check(existing == DENY)
        except self.iam.exceptions.NoSuchEntityException:
            existing = None
        if change and opened and existing:
            self.iam.delete_user_policy(**args)
        elif change and not opened and existing is None:
            self.iam.put_user_policy(**args, PolicyDocument=encode(DENY).decode())
        if change:
            return self.permission(side, opened)
        check((existing is None) == opened)
        arn = self.users[side]
        actions = ["s3:PutObject", "s3:DeleteObject"]
        result = self.iam.simulate_principal_policy(PolicySourceArn=arn, ActionNames=actions,
                                                    ResourceArns=[self.cfg[side+"ObjectARN"]])
        decisions = {entry["EvalActionName"]: entry["EvalDecision"] for entry in result["EvaluationResults"]}
        check(decisions == dict.fromkeys(actions, "allowed" if opened else "explicitDeny"))

    def verify(self, original=True):
        storage = storage_module()
        target = storage.S3(self.app["s3"])
        if not original:
            next(iter(target.keys()), None)
            return
        objects = storage.index(target)
        check(objects == self.manifest["objects"])
        db = self.app["rebuild"]
        sql = """SELECT json_build_array(system_identifier::text,
        COALESCE((SELECT json_agg(json_build_array(to_jsonb(b)) ORDER BY id) FROM storage.buckets b),'[]'),
        COALESCE((SELECT json_agg(to_jsonb(o) ORDER BY bucket_id,name) FROM storage.objects o),'[]'))
        FROM pg_control_system() WHERE NOT pg_is_in_recovery()"""
        command = ["docker", "--context", db["contexts"]["A"], "exec", "--user", "postgres",
                   db["prefix"]+"-a", "psql", "-XqAtw", "-h", "/tmp", "-U", "supabase_admin", "-d",
                   "postgres", "-v", "ON_ERROR_STOP=1", "-c", sql]
        rows = parse(subprocess.check_output(command, stderr=subprocess.DEVNULL, timeout=20))
        check(rows[0] == self.req["systemId"] and storage.digest(rows) == self.req["catalog"])
        storage.verify_catalog(objects, rows[2])

    def deploy(self, action, request):
        reply = parse(subprocess.run(["/usr/bin/python3", "-I", "-B", str(self.apps), action, "--config",
                                     self.cfg["appsConfig"]], input=encode(request), stdout=subprocess.PIPE,
                                     stderr=subprocess.DEVNULL, check=True, timeout=180).stdout)
        if request.get("primary", "A") != "A":
            check(reply["primary"] == request["primary"] and reply["writerEpoch"] == request["writerEpoch"])
        fields = ("projectId", "systemId", "attempt", "plan", "fence", "manifest", "destination", "origin",
                  "signingSHA256", "pgsodiumSHA256", "challenge", "operation", "clone", "catalog", "objects")
        check(all(reply[k] == request[k] for k in fields) and reply["verified"] is True
              and reply["phase"] == ("stopped" if action == "stop" else "running"))


def run(db, cfg, req, backend=Cloud):
    check(req["direction"] == "region" and req["seal"] is None and
          all(req[k] == cfg["identity"][k] and type(req[k]) is type(cfg["identity"][k]) for k in IDENTITY))
    check(all(re.fullmatch("[0-9a-f]{32}", req[k]) for k in ("attempt", "challenge", "nonce")))
    op = req["operation"]
    binding = digest(encode([cfg, req["attempt"]]))
    db.execute("CREATE TABLE IF NOT EXISTS authority(id INTEGER PRIMARY KEY, binding TEXT, fence TEXT, phase TEXT, plan TEXT)")
    db.execute("CREATE TABLE IF NOT EXISTS challenges(id TEXT PRIMARY KEY)")
    row = db.execute("SELECT binding,fence,phase FROM authority WHERE id=1").fetchone()
    if not row:
        check(op == "acquire" and req["fence"] is None)
        row = binding, secrets.token_hex(32), "claiming"
        db.execute("INSERT INTO authority VALUES(1,?,?,?,?)", (*row, req["plan"]))
    owner, token, phase = row
    check(owner == binding and (req["fence"] == token or
          (req["fence"] is None and op in ("acquire", "fence", "abort", "discarded"))))
    db.execute("INSERT INTO challenges VALUES(?)", (req["challenge"],))
    db.commit()

    def advance(new):
        nonlocal phase
        db.execute("UPDATE authority SET phase=? WHERE id=1", (new,))
        db.commit()
        phase = new

    cloud = backend(cfg, req)
    request = dict(req, fence=token)
    if op == "acquire":
        check(phase in ("claiming", "closed"))
        if phase == "claiming":
            cloud.permission("target", change=True)
            cloud.permission("source", change=True)
            cloud.instances(stop=True)
            advance("closed")
    cloud.instances()
    cloud.permission("source")
    if phase != "activating":
        cloud.permission("target", opened=phase == "active")
    if op in ("acquire", "fence"):
        check(phase == "closed")
    elif op in ("start", "inspect"):
        check(phase in ("closed", "starting", "ready"))
        if op == "start":
            if phase != "ready":
                advance("starting")
                cloud.verify()
                cloud.deploy("start", request)
                advance("ready")
        if phase == "ready":
            cloud.deploy("inspect", request)
            cloud.verify()
    elif op == "activate":
        check(phase in ("ready", "activating", "active"))
        cloud.deploy("inspect", request)
        if phase == "ready":
            cloud.verify()
            cloud.instances()
            cloud.permission("source")
            cloud.lease()
            db.execute("CREATE TABLE IF NOT EXISTS activation(id INTEGER PRIMARY KEY, request BLOB)")
            db.execute("INSERT INTO activation VALUES(1,?)", (encode(request),))
            advance("activating")
        check(parse(db.execute("SELECT request FROM activation WHERE id=1").fetchone()[0])["term"] == req["term"])
        cloud.lease()
        cloud.permission("target", opened=True, change=phase == "activating")
        cloud.lease()
        advance("active")
    elif op == "active":
        check(phase == "active")
        cloud.lease()
        active = parse(db.execute("SELECT request FROM activation WHERE id=1").fetchone()[0])
        old = active.get("primary", "A"), active.get("writerEpoch", "0")
        new = req.get("primary", "A"), req.get("writerEpoch", "0")
        check(active["term"] == req["term"])
        if new != ("A", "0"):
            cloud.election()
        if old != new:
            check(old == ("A", "0") and new[0] in ("B", "C"))
            cloud.deploy("rebind", request)
            cloud.lease()
            cloud.election()
            db.execute("UPDATE activation SET request=? WHERE id=1", (encode(request),))
            db.commit()
        cloud.deploy("inspect", request)
        cloud.verify(False)
    elif op in ("abort", "discarded"):
        check(phase in ("closed", "starting", "ready", "aborting", "aborted"))
        if op == "abort" and phase != "aborted":
            if phase != "closed":
                advance("aborting")
                cloud.deploy("stop", request)
            advance("aborted")
        check(phase == "aborted")
    else:
        raise ValueError()
    cloud.instances()
    cloud.permission("source")
    cloud.permission("target", opened=phase == "active")
    ready = phase in ("active", "ready")
    return dict(request, source="fenced", target="active" if phase == "active" else "isolated",
                exclusive=True, drained=True, externalFence=True, credentialsVerified=True, oldRegionDenied=True,
                caughtUp=ready, verified=ready, discarded=phase == "aborted")


def proof(db, req, backend=Cloud):
    # Never take the orchestration lock here: a long deploy must not starve witness renewals.
    row = db.execute("SELECT binding,fence,phase,plan FROM authority WHERE id=1").fetchone()
    check(row and row[2] in ("closed", "starting", "ready", "activating", "active")
          and re.fullmatch("[0-9a-f]{64}", row[3]) and re.fullmatch("[0-9a-f]{64}", req["nonce"]))
    cfg = parse(read(CONFIG / (row[3]+".json")))
    check(row[0] == digest(encode([cfg, req["attempt"]])) and row[1] == req["fence"])
    identity = cfg["identity"]
    check(all(req[k] == cfg["control"][k] for k in ("controller", "witness", "rebuildSHA256", "clusterId"))
          and req["manifestSHA256"] == identity["manifest"] and req["systemId"] == identity["systemId"]
          and req["projectId"] == identity["projectId"])
    cloud = backend(cfg, identity, proof=True)
    cloud.instances()
    cloud.permission("source")
    current = db.execute("SELECT binding,fence,phase,plan FROM authority WHERE id=1").fetchone()
    check(current and current[:2] == row[:2] and current[3] == row[3]
          and current[2] in ("closed", "starting", "ready", "activating", "active"))
    return dict(req, exclusive=True, externalFence=True, oldRegionDenied=True)


def monitor(db, backend=Cloud):
    row = db.execute("SELECT binding,phase,plan FROM authority WHERE id=1").fetchone()
    if not row or row[1] not in ("activating", "active", "revoking", "revoked"):
        return
    check(re.fullmatch("[a-f0-9]{64}", row[2]))
    cfg = parse(read(CONFIG / (row[2]+".json")))
    request = parse(db.execute("SELECT request FROM activation WHERE id=1").fetchone()[0])
    check(row[0] == digest(encode([cfg, request["attempt"]])))
    cloud = backend(cfg, request)
    if row[1] in ("activating", "active"):
        try:
            cloud.lease()
            cloud.instances()
            cloud.permission("source")
            return
        except Exception:
            db.execute("UPDATE authority SET phase='revoking' WHERE id=1")
            db.commit()
    try:
        cloud.permission("target", opened=False, change=True)
    finally:
        cloud.deploy("stop", dict(request, operation="abort", challenge=secrets.token_hex(16)))
    db.execute("UPDATE authority SET phase='revoked' WHERE id=1")
    db.commit()
    raise ValueError("target revoked")


def main():
    os.umask(0o077)
    watching = len(sys.argv) == 3 and sys.argv[1] == "--monitor"
    check(watching or sys.argv[1:] in ([], ["--proof"]))
    os.environ.clear()
    os.environ.update(PATH="/usr/local/bin:/usr/bin:/bin", HOME=pwd.getpwuid(os.geteuid()).pw_dir, LC_ALL="C")
    req = {"projectId": sys.argv[2]} if watching else parse(sys.stdin.buffer.read(65537))
    check(re.fullmatch("[a-zA-Z0-9_-]{1,128}", req["projectId"]))
    private(CONFIG, True)
    private(STATE, True)
    path = STATE / (req["projectId"]+".sqlite")
    if not watching and sys.argv[1:]:
        private(path)
        with sqlite3.connect(path.as_uri() + "?mode=ro", uri=True) as db:
            print(encode(proof(db, req)).decode())
        return
    if not watching:
        check(re.fullmatch("[a-f0-9]{64}", req["plan"]))
        cfg = parse(read(CONFIG / (req["plan"]+".json")))
    fd = os.open(STATE, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if watching and not os.path.lexists(path):
            return
        if os.path.lexists(path):
            private(path)
        with sqlite3.connect(path) as db:
            db.execute("PRAGMA synchronous=FULL")
            if watching:
                monitor(db)
            else:
                print(encode(run(db, cfg, req)).decode())
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        sys.exit("Regional authority blocked. Verify the current attempt, instance isolation and S3 permissions.")
