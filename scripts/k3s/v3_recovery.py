"""Private V3 backup sets. Archive to a separate management volume, recover only in isolation."""
import argparse
import base64
from contextlib import contextmanager
import datetime as dt
import fcntl
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import secrets
import stat
import sys
import time

import checkpoint
import core_pg
import elastic_pg
import release
import v3_backup
import v3_evolve
from compute import require

CLOCK="""SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')"""


def utc(value):
    require(isinstance(value,str) and re.fullmatch(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,6})?Z",value),
            "expected UTC timestamp ending in Z")
    return dt.datetime.strptime(value,"%Y-%m-%dT%H:%M:%S.%fZ" if "." in value else "%Y-%m-%dT%H:%M:%SZ")


def bind(record):
    return {key:record[key] for key in ("operation","namespace","name","keysUID")} | dict(
        cluster=record["identity"]["cluster"],namespaceUID=record["identity"]["namespaceUID"])


def snapshot(path):
    r=checkpoint.snapshot(path)
    require(r and r.get("installed"),"installed V3 project required")
    e=r.get("evolution",{})
    if e.get("phase")=="complete":
        return e["ha"]
    require(e.get("phase") in (None,"cancelled"),"evolution in progress")
    return r


def check(call,r):
    for ns,key in [("kube-system","cluster"),(r["namespace"],"namespaceUID")]:
        require(json.loads(call("get","namespace/"+ns,"-o","json"))["metadata"]["uid"]==r["identity"][key],
                "wrong cluster or namespace")
    secret=v3_evolve._get(call,r,"secret/"+r["name"]+"-pg-keys")
    require(secret["metadata"]["uid"]==r["keysUID"] and secret["immutable"],"database keys replaced")


def registered_receivers(r):
    layout = r["identity"]
    db = r["database"]
    state = db["failover"]
    replication = db["replication"]
    pin = replication["identity"]
    starter = layout.get("starterRole") in ("standby","mixed")
    count = 1 if starter else 2
    peers = layout["replicas"]
    names = state["receiverNames"]
    require(replication["synchronous"] is True and pin.get("starter",False) is starter
            and len(peers)==len(state["followers"])==len(names)==len(set(names))==count
            and peers==pin["cores"] and all(names), "incomplete registered receiver set")
    registered = [layout["db"],*peers]
    current = [state["anchor"],*state["followers"]]
    require(all(len({node[k] for node in registered})==count+1 for k in ("name","uid","ip"))
            and all(current.count(node)==1 for node in registered)
            and (state["generation"]>0 or registered==current), "database membership changed")


def check_streams(call,r,sql):
    import compute_nodes
    s = r["database"]["failover"]
    registered_receivers(r)
    layout = r["identity"]
    if layout.get("starterRole") in ("standby","mixed"):
        import starter_evolve
        require("witness" in layout, "missing voter registration")
        pair = layout["witness"] is None
        inventory = starter_evolve.checked_voters(call,layout,r["operation"],allow_pair=pair)
        if not pair:
            starter_evolve.live_witness(call,layout)
        nodes = {name:member for name,(member,_) in inventory.items()}
    else:
        require(layout.get("witness") is None, "unexpected witness")
        nodes = {n["name"]:n for n,_ in compute_nodes._inventory(call)}
    for member in [s["anchor"],*s["followers"]]:
        live = nodes.get(member["name"])
        require(live and live["ready"] and all(live[k]==member[k] for k in ("uid","ip")),
                "registered database node unavailable or replaced")
    writer = v3_evolve._get(call,r,"deployment/"+s["primary"])
    require(writer["metadata"]["uid"]==s["uid"] and
            writer["spec"]["template"]["spec"]["nodeName"]==s["anchor"]["name"], "writer replaced")
    system = r["database"]["replication"]["identity"]["system"]
    require(re.fullmatch(r"[1-9][0-9]{0,19}",system), "invalid database system identifier")
    floor = sql("SELECT pg_current_wal_flush_lsn() FROM pg_control_system() "
                f"WHERE NOT pg_is_in_recovery() AND system_identifier={system}")
    v3_backup.lsn(floor)
    require(sql("SHOW synchronous_standby_names")==core_pg.SYNC and
            core_pg.verify_receivers(call,sql,s["primary"],s["followers"],True,receivers=s["receiverNames"]),
            "all registered TLS synchronous receivers required")
    for ref,node in zip(s["receiverNames"],s["followers"]):
        obj = v3_evolve._get(call,r,"deployment/"+ref)
        require(obj["spec"]["template"]["spec"]["nodeName"]==node["name"] and
                obj["spec"]["selector"]["matchLabels"].get("sbi-standby")==ref,
                "receiver deployment changed")
        require(core_pg.sql(call,ref,"supabase_admin",f"""SELECT pg_is_in_recovery()
            AND current_setting('fsync')='on' AND NOT pg_is_wal_replay_paused()
            AND system_identifier={system} AND pg_last_wal_replay_lsn()>='{floor}'
            FROM pg_control_system()""")=="t","receiver system or replay position mismatch")


def source(call,r):
    check(call,r)
    if r["identity"].get("single"):
        writer,_=v3_evolve._guard(call,r)
        return dict(r,database=dict(failover=writer,replication=dict(identity=dict(system=writer["system"]))))
    require(not r.get("migration") and r["identity"].get("replicas"),"requires stable V3 HA or single")
    s=r["database"]["failover"]
    require(s["phase"]=="watch" and not s.get("failures"),"unstable writer")
    svc=v3_evolve._get(call,r,"service/"+r["name"]+"-pg")
    require(svc["metadata"]["uid"]==s["serviceUID"] and svc["spec"]["selector"]==s["selector"],
            "writer service changed")
    sql=lambda q:core_pg.sql(call,s["primary"],"supabase_admin",q)
    check_streams(call,r,sql)
    return r


@contextmanager
def lock(path):
    require(path.is_absolute(),"absolute repository required")
    path.mkdir(mode=0o700,exist_ok=True)
    fd=os.open(path,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    try:
        info=os.fstat(fd)
        require(info.st_uid==os.geteuid() and stat.S_IMODE(info.st_mode)==0o700,"repository must be private")
        fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB)
        yield
    finally:
        os.close(fd)


def directory(root,ref):
    require(isinstance(ref,str) and re.fullmatch(r"set-[0-9a-f]{16}",ref),"invalid backup set")
    path=root/ref
    info=path.lstat()
    require(stat.S_ISDIR(info.st_mode) and info.st_uid==os.geteuid() and stat.S_IMODE(info.st_mode)==0o700,
            "unsafe backup set")
    return path


def catalog(root,r,ref):
    item=checkpoint.snapshot(directory(root,ref)/"catalog")
    require(item and item["identity"]==bind(r) and item["ref"]==ref,"backup identity changed")
    version=item["meta"].get("jwtBinding")
    require("jwtBinding" not in item["meta"] or (type(version) is int and version==1),
            "unknown database binding version")
    return item


def save(path,item):
    with checkpoint.locked(path/"catalog") as journal:
        journal.write(item)


def identity_parameters(r,secret,system):
    """Derive only the comparison values. Raw signing material stays on the source."""
    require(re.fullmatch(r"[1-9][0-9]{0,19}",system) and secret["immutable"] is True
            and secret["metadata"]["uid"]==r["keysUID"]
            and secret["metadata"]["annotations"][elastic_pg.OWNER]==r["operation"]
            and not secret["metadata"].get("deletionTimestamp"),"database identity changed")
    key=base64.b64decode(secret["data"]["PGRST_JWT_SECRET"],validate=True)
    sodium=base64.b64decode(secret["data"]["sodium"],validate=True)
    require(len(key)>=32 and len(sodium)>=32,"missing database credentials")
    scope=json.dumps([bind(r),system,hashlib.sha256(sodium).hexdigest()],sort_keys=True).encode()
    expected=hmac.digest(key,b"sbi/v3-backup/v1\0"+scope,"sha256").hex()
    nonce=secrets.token_hex(16)
    digest=hashlib.sha256(nonce.encode()+b":"+key).hexdigest()
    return dict(system=system,sodiumSHA256=hashlib.sha256(sodium).hexdigest(),
                expected=expected,nonce=nonce,digest=digest)


def identity_sql(r,secret,system,*,enroll=False,restoring=False,legacy=False):
    """Only the pinned project Secret may authorize a live writer enrollment."""
    return _identity_sql(**identity_parameters(r,secret,system),enroll=enroll,restoring=restoring,legacy=legacy)


def restored_identity_sql(parameters):
    require(set(parameters)=={"system","sodiumSHA256","expected","nonce","digest"}
            and re.fullmatch("[1-9][0-9]{0,19}",parameters["system"])
            and re.fullmatch("[a-f0-9]{32}",parameters["nonce"])
            and all(re.fullmatch("[a-f0-9]{64}",parameters[k]) for k in ("sodiumSHA256","expected","digest")),
            "invalid recovery comparison")
    return _identity_sql(**parameters,enroll=False,restoring=True,legacy=False)


def _identity_sql(*,system,sodiumSHA256,expected,nonce,digest,enroll,restoring,legacy):
    # SQL is sent on stdin. Do not include raw JWT or sodium keys.
    missing="true" if enroll else ("old IS NOT NULL" if legacy else "false")
    guard=f"""
SET search_path=pg_catalog;
SELECT system_identifier::text='{system}'
 AND encode(sha256(pg_read_binary_file('/etc/postgresql-custom/pgsodium_root.key')),'hex')='{sodiumSHA256}'
 AND (old IS NULL OR encode(sha256(convert_to('{nonce}:'||old,'UTF8')),'hex')='{digest}')
 AND (CASE WHEN marker IS NULL THEN {missing} ELSE marker='{expected}' END)
 AND marker IS NOT DISTINCT FROM
   (SELECT substr(v,length('sbi.v3_jwt_v1=')+1) FROM pg_db_role_setting s,unnest(s.setconfig) v
    WHERE setdatabase=(SELECT oid FROM pg_database WHERE datname='postgres')
      AND setrole=0 AND starts_with(v,'sbi.v3_jwt_v1='))
 AND NOT EXISTS (SELECT FROM pg_db_role_setting s,unnest(s.setconfig) v
    WHERE setdatabase=(SELECT oid FROM pg_database WHERE datname='postgres')
      AND setrole=0 AND starts_with(v,'app.settings.jwt_secret=')
      AND substr(v,length('app.settings.jwt_secret=')+1) IS DISTINCT FROM old) AS accepted
 FROM pg_control_system(), (SELECT current_setting('app.settings.jwt_secret',true) AS old,
    current_setting('sbi.v3_jwt_v1',true) AS marker) evidence"""
    if restoring:
        require(not enroll,"cannot register a recovery copy")
        return guard+" WHERE pg_is_in_recovery() AND pg_is_wal_replay_paused() AND current_setting('transaction_read_only')='on';"
    if not enroll:
        return guard+" WHERE NOT pg_is_in_recovery();"
    # Lock only the transaction performing the first registration. A concurrent
    # setting change invalidates the catalog comparison, never an overwrite.
    return f"""BEGIN;
SET LOCAL lock_timeout='5s';
SET LOCAL search_path=pg_catalog;
LOCK TABLE pg_db_role_setting IN SHARE ROW EXCLUSIVE MODE;
{guard} WHERE NOT pg_is_in_recovery()
\\gset
\\if :accepted
SELECT 'ALTER DATABASE postgres SET sbi.v3_jwt_v1 TO ''{expected}'''
 WHERE current_setting('sbi.v3_jwt_v1',true) IS NULL
\\gexec
\\else
SELECT 1/0;
\\endif
COMMIT;
SELECT 'verified';"""


def verify_bound_writer(call,r):
    """Verify a previously enrolled writer, without changing any roles or settings."""
    check(call,r)
    state=r["database"]["failover"]
    system=r["database"]["replication"]["identity"]["system"]
    keys=v3_evolve._get(call,r,"secret/"+r["name"]+"-pg-keys")
    api=v3_evolve._get(call,r,"secret/"+r["name"]+"-api")
    require(api["immutable"] and hmac.compare_digest(api["data"]["PGRST_JWT_SECRET"],keys["data"]["PGRST_JWT_SECRET"]),
            "API signing identity changed")
    guard=identity_sql(r,keys,system)
    require(core_pg.sql(call,state["primary"],"supabase_admin",guard)=="t","unverified writer")
    return guard


def verify_writer(call,r,root,system,*,initialize=False):
    name=r["database"]["failover"]["primary"]
    proof=dict(identity=bind(r),system=system,version=1)
    with checkpoint.locked(root/"database-identity") as journal:
        previous=journal.read()
        require(previous==proof or (initialize and previous is None),"database identity receipt conflict")
        if previous is None:
            for path in root.glob("set-*"):
                if (path/"catalog"/"checkpoint.json").exists():
                    require("jwtBinding" not in catalog(root,r,path.name)["meta"],
                            "database identity receipt missing")
        secret=v3_evolve._get(call,r,"secret/"+r["name"]+"-pg-keys")
        api=v3_evolve._get(call,r,"secret/"+r["name"]+"-api")
        require(api["immutable"] is True and hmac.compare_digest(
            api["data"]["PGRST_JWT_SECRET"],secret["data"]["PGRST_JWT_SECRET"]),
            "database and API signing credentials disagree")
        def query(enroll):
            try:
                statement=identity_sql(r,secret,system,enroll=enroll)
                return core_pg.sql(call,name,"supabase_admin",statement)
            except RuntimeError:
                raise ValueError("database identity verification failed") from None
        if previous is None:
            require(query(True)=="verified","database identity registration failed")
        require(query(False)=="t","database signing identity conflict")
        if previous is None:
            journal.write(proof)


def create(call,r,root):
    import v3_archive
    r=source(call,r)
    ref="set-"+secrets.token_hex(8)
    path=root/ref
    meta=v3_backup.backup(call,r,ref,before_capture=lambda system:
                          verify_writer(call,r,root,system,initialize=True))
    path.mkdir(mode=0o700)
    meta["jwtBinding"]=1
    name=r["database"]["failover"]["primary"]
    start=core_pg.sql(call,name,"supabase_admin",CLOCK)
    utc(start)
    v3_archive.export(call,r,path,meta)
    item=dict(identity=bind(r),ref=ref,meta=meta,start=start,writer=name,end=None)
    save(path,item)
    return seal(call,r,root,ref)


def seal(call,r,root,ref):
    import v3_archive
    item=catalog(root,r,ref)
    r=source(call,r)
    state=r["database"]["failover"]
    meta=item["meta"]
    name=state["primary"]
    require(state["generation"]==meta["generation"] and name==item["writer"]
            and r["database"]["replication"]["identity"]["system"]==meta["system"],"take a new base after promotion")
    require(meta.get("jwtBinding")==1,"create a new verified base before extending this archive")
    require(elastic_pg.reviewed_image(meta)==elastic_pg.reviewed_image(r),
            "create a new base after changing the PostgreSQL build")
    verify_writer(call,r,root,meta["system"])
    # A later committed XID allows recovery_target_time to stop before it,
    # including on quiet clusters. Never advertise wall time after the switch.
    sql=lambda q:core_pg.sql(call,name,"supabase_admin",q)
    end=sql(CLOCK)
    require(utc(end)>utc(item["end"] or item["start"]),"database clock regressed")
    sql("BEGIN; SELECT txid_current(); COMMIT;")
    result=v3_archive.archive(call,r,root/ref,meta,switch=True)
    require(result["segments"]>0,"no closed WAL")
    item.update(end=end,archive=result)
    save(root/ref,item)
    return item


def restore(call,r,root,ref,target,node,*,with_uid=False,drill=None):
    import v3_archive,v3_restore
    item=catalog(root,r,ref)
    require(item["end"] and utc(item["start"])<=utc(target)<=utc(item["end"]),"target outside verified window")
    check(call,r)
    path=directory(root,ref)
    result=v3_archive.verify(path,item["meta"])
    require(result["segments"]>=item["archive"]["segments"]>0 and
            result["baseSHA256"]==item["archive"]["baseSHA256"],"backup incomplete")
    return v3_restore.restore(call,r,path,item["meta"],target,node,secrets.token_hex(5),with_uid=with_uid,**({"drill":drill} if drill else {}))


def cycle(call,r,root,age):
    name=r["database"]["failover"]["primary"] if not r["identity"].get("single") else r["name"]+"-pg"
    candidates=[]
    for path in root.glob("set-*"):
        if (path/"catalog"/"checkpoint.json").exists():
            item=catalog(root,r,path.name)
            if item["writer"]==name and item["meta"].get("jwtBinding")==1:
                candidates.append(item)
    if candidates:
        latest=max(candidates,key=lambda i:i["start"])
        if (utc(core_pg.sql(call,name,"supabase_admin",CLOCK))-utc(latest["start"])).total_seconds()<age:
            # An in-place upgrade can keep the writer name and generation.
            # Never append across builds or fall back to an older matching set.
            meta=latest["meta"]
            if elastic_pg.reviewed_image(meta)!=elastic_pg.reviewed_image(r):
                live=source(call,r)
                require(live["database"]["failover"]["generation"]==meta["generation"]
                        and live["database"]["replication"]["identity"]["system"]==meta["system"],
                        "backup identity changed during build transition")
                return create(call,r,root)
            return seal(call,r,root,latest["ref"])
    return create(call,r,root)


def main(argv):
    parser=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("action",choices=("backup","archive","watch","list","verify","restore","cleanup"))
    parser.add_argument("--state",type=Path,required=True)
    parser.add_argument("--authorize-cluster",required=True)
    parser.add_argument("--kubeconfig",required=True)
    parser.add_argument("--repo",type=Path,required=True)
    parser.add_argument("--set",dest="ref")
    parser.add_argument("--target",help="UTC, e.g. 2026-12-18T00:00:00.123456Z")
    parser.add_argument("--node")
    parser.add_argument("--pod")
    parser.add_argument("--interval",type=int,default=300)
    parser.add_argument("--full-every",type=int,default=86400)
    a=parser.parse_args(argv)
    require(a.state.is_absolute() and a.repo.is_absolute() and a.state.resolve()!=a.repo.resolve()
            and a.state.resolve() not in a.repo.resolve().parents,"use separate absolute paths")
    require(10<=a.interval<a.full_every,"invalid archive or base interval")
    require(bool(a.ref)==(a.action in ("archive","verify","restore")),"unexpected or missing --set")
    if a.action=="restore":
        require(a.node and a.target,"restore requires --node and --target")
        utc(a.target)
    if a.action=="cleanup":
        require(a.pod,"cleanup requires --pod")
    def execute():
        import v3_archive
        r=snapshot(a.state)
        require(r["identity"]["cluster"]==a.authorize_cluster,"cluster mismatch")
        call=release.kubectl(a.kubeconfig,r["namespace"])
        if a.action=="cleanup":
            import v3_restore
            v3_restore.cleanup(call,r,a.pod)
            return dict(removed=a.pod)
        if a.action=="list":
            return [catalog(a.repo,r,p.name) for p in sorted(a.repo.glob("set-*"))
                    if (p/"catalog"/"checkpoint.json").exists()]
        if a.action=="verify":
            item=catalog(a.repo,r,a.ref)
            return v3_archive.verify(a.repo/a.ref,item["meta"])
        if a.action=="restore":
            pod=restore(call,r,a.repo,a.ref,a.target,a.node)
            return dict(pod=pod,target=a.target,paused=True,readOnly=True)
        import v3_joint
        with checkpoint.runtime_reader(a.state):
            observation = v3_joint.SourceGuard(call,a.state,r)
            observation.check()
            if a.action=="backup":
                result = create(call,r,a.repo)
            elif a.action=="archive":
                result = seal(call,r,a.repo,a.ref)
            else:
                result = cycle(call,r,a.repo,a.full_every)
            observation.check()
            return result
    while True:
        try:
            with lock(a.repo):
                result=execute()
            print(json.dumps(result),flush=True)
        except (ValueError,OSError,KeyError,RuntimeError) as error:
            if a.action!="watch":
                raise
            print("backup blocked",str(error) if type(error) is ValueError else type(error).__name__,
                  file=sys.stderr,flush=True)
        if a.action!="watch":
            break
        time.sleep(a.interval)
