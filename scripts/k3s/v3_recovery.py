"""Private V3 backup sets. Archive to a separate management volume, recover only in isolation."""
import argparse
from contextlib import contextmanager
import datetime as dt
import fcntl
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
    require(sql("SHOW synchronous_standby_names")==core_pg.SYNC and
            core_pg.verify_receivers(call,sql,s["primary"],s["followers"],True,receivers=s["receiverNames"]),
            "two healthy TLS synchronous replicas required")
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
    return item


def save(path,item):
    with checkpoint.locked(path/"catalog") as journal:
        journal.write(item)


def create(call,r,root):
    import v3_archive
    r=source(call,r)
    ref="set-"+secrets.token_hex(8)
    path=root/ref
    path.mkdir(mode=0o700)
    meta=v3_backup.backup(call,r,ref)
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


def restore(call,r,root,ref,target,node):
    import v3_archive,v3_restore
    item=catalog(root,r,ref)
    require(item["end"] and utc(item["start"])<=utc(target)<=utc(item["end"]),"target outside verified window")
    check(call,r)
    path=directory(root,ref)
    result=v3_archive.verify(path,item["meta"])
    require(result["segments"]>=item["archive"]["segments"]>0 and
            result["baseSHA256"]==item["archive"]["baseSHA256"],"backup incomplete")
    return v3_restore.restore(call,r,path,item["meta"],target,node,secrets.token_hex(5))


def cycle(call,r,root,age):
    name=r["database"]["failover"]["primary"] if not r["identity"].get("single") else r["name"]+"-pg"
    candidates=[]
    for path in root.glob("set-*"):
        if (path/"catalog"/"checkpoint.json").exists():
            item=catalog(root,r,path.name)
            if item["writer"]==name:
                candidates.append(item)
    if candidates:
        latest=max(candidates,key=lambda i:i["start"])
        if (utc(core_pg.sql(call,name,"supabase_admin",CLOCK))-utc(latest["start"])).total_seconds()<age:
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
        if a.action=="backup":
            return create(call,r,a.repo)
        if a.action=="archive":
            return seal(call,r,a.repo,a.ref)
        return cycle(call,r,a.repo,a.full_every)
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
