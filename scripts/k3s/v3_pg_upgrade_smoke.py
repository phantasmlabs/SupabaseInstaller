"""Verify both PITR windows across a same-writer PostgreSQL build change in Docker."""
import argparse
import json
from pathlib import Path
import sys
import tempfile
import time
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
from compute import require
import core_pg
import elastic_pg
import p8_control as lab
import project_lifecycle
import project_services as services
import runtime_catalog
import v3_archive
import v3_recovery as recovery
import v3_restore
import v3_smoke

OLD,NEW=runtime_catalog.SERVICE_PAIRS["postgres"]
EVENTS="SELECT string_agg(id::text,',' ORDER BY id) FROM public.p5_upgrade_events"


def upgrade(call,r):
    # Exercise the PostgreSQL portion of the service release in the disposable
    # project. Do not change unrelated app versions or accept caller-supplied tags.
    state=r["database"]["failover"]
    names=dict(zip(("standby","standby2"),state["receiverNames"]))
    require(len(names)==2,"two synchronous candidates required")
    names.update(postgres=state["primary"],realtime="shop-realtime")
    def get(key):
        return json.loads(call("get","deployment/"+names[key],"-o","json"))
    objects={key:get(key) for key in names}
    planned={}
    for key,obj in objects.items():
        if key=="realtime":
            continue
        require(services.image(obj)==OLD,"unexpected initial build")
        planned[key]=project_lifecycle._patch(call,obj,services.edits(obj,key,NEW),dry=True)
    for key,wanted in services.sequence(objects,planned):
        obj=get(key)
        require(services.signature(obj)==services.signature(objects[key]),"workload drift")
        services.before_patch(call,r,key,obj,wanted)
        after=project_lifecycle._patch(call,obj,services.workload_edits(obj,key,wanted))
        require(services.signature(after)==services.signature(wanted),"unexpected rollout")
        services.rollout(call,r,key,after)
        objects[key]=after
        print("rolled",key,after["spec"]["replicas"],flush=True)


def exercise(call,args,journal,root):
    require(args.namespace=="lab" and args.name=="shop" and args.database_node.startswith("sbi-v3-"),
            "disposable V3 lab only")
    record=journal.read()
    state=record["database"]["failover"]
    writer=state["primary"]
    doc,_=runtime_catalog.catalog()
    nodes=[args.database_node,*args.replica_node,args.restore_node]
    platform="linux/"+json.loads(call("get","node/"+nodes[0],"-o","json"))["status"]["nodeInfo"]["architecture"]
    locks={tag:runtime_catalog.pin(doc,platform,tag) for tag in (OLD,NEW)}
    for node in nodes:
        for tag,lock in locks.items():
            status=json.loads(lab.docker("exec",node,"crictl","inspecti",runtime_catalog.canonical(tag)))["status"]
            require(status["id"]==lock["config"],"wrong imported image")
    def sql(query):
        return core_pg.sql(call,writer,"supabase_admin",query)
    def check_build(tag):
        for ref in [writer,*state["receiverNames"]]:
            dep=json.loads(call("get","deployment/"+ref,"-o","json"))
            if ref==writer:
                require(dep["metadata"]["uid"]==state["uid"],"writer replaced")
            elastic_pg.verify_build(dict(runtimePostgres=tag),services.pod(dep))
            selector=",".join(k+"="+v for k,v in dep["spec"]["selector"]["matchLabels"].items())
            pod,=json.loads(call("get","pods","-l",selector,"-o","json"))["items"]
            pg,=[c for c in pod["status"]["containerStatuses"] if c["name"]=="postgres"]
            runtime_catalog.verify_image(locks[tag],tag,pg)
    def window(base,tag,num):
        require(base["meta"].get("runtimePostgres")==tag and base["writer"]==writer,"wrong base")
        sql(f"INSERT INTO public.p5_upgrade_events VALUES ({num})")
        target=sql(recovery.CLOCK)
        sql(f"DELETE FROM public.p5_upgrade_events WHERE id={num}")
        sealed=recovery.cycle(call,record,root,86400)
        require(sealed["ref"]==base["ref"] and sealed["archive"]["segments"]>base["archive"]["segments"],
                "WAL extension missing")
        return sealed,target
    check_build(OLD)
    record["runtimePostgres"]=OLD
    journal.write(record)
    sql("CREATE TABLE public.p5_upgrade_events(id integer PRIMARY KEY); INSERT INTO public.p5_upgrade_events VALUES (1)")
    first=window(recovery.cycle(call,record,root,86400),OLD,2)
    print("old archive sealed",flush=True)
    services.verify_db(call,record)
    upgrade(call,record)
    check_build(NEW)
    record["runtimePostgres"]=NEW
    journal.write(record)
    services.verify_db(call,record)
    require(sql(EVENTS)=="1","upgrade changed live data")
    try:
        recovery.seal(call,record,root,first[0]["ref"])
    except ValueError as exc:
        require("changing the PostgreSQL build" in str(exc),"unexpected rejection")
    else:
        raise ValueError("old archive extended with new binaries")
    sql("INSERT INTO public.p5_upgrade_events VALUES (3)")
    second=window(recovery.cycle(call,record,root,86400),NEW,4)
    old,fresh=first[0],second[0]
    require(fresh["ref"]!=old["ref"] and
            all(fresh["meta"][k]==old["meta"][k] for k in ("system","generation","timeline")),
            "rotation must change the base without a promotion")
    print("new archive sealed, original writer and timeline",flush=True)
    windows=[]
    for (item,target),expected in ((first,"1,2"),(second,"1,3,4")):
        ref=item["ref"]
        tag=item["meta"]["runtimePostgres"]
        path=root/ref
        segment=sorted((path/"wal").iterdir())[-1]
        absent=path/"missing"
        segment.rename(absent)
        try:
            try:
                v3_archive.verify(path,item["meta"])
            except FileNotFoundError as exc:
                require(Path(exc.filename)==segment,"wrong missing segment")
            else:
                raise ValueError("missing WAL not detected")
        finally:
            absent.rename(segment)
        began=time.monotonic()
        pod=recovery.restore(call,record,root,ref,target,args.restore_node)
        try:
            obj=json.loads(call("get","pod/"+pod,"-o","json"))
            runtime_catalog.verify_image(locks[tag],tag,obj["status"]["containerStatuses"][0])
            query=EVENTS+" WHERE pg_is_in_recovery() AND current_setting('transaction_read_only')='on'"
            actual=call("exec",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin","-d","postgres",
                        "-v","ON_ERROR_STOP=1","-c",query).decode().strip()
            require(actual==expected,"wrong PITR boundary or writable recovery")
            windows.append(dict(build=tag,config=locks[tag]["config"],start=item["start"],end=item["end"],
                                target=target,segments=item["archive"]["segments"],missingWalRejected=True,
                                restoreSeconds=round(time.monotonic()-began,3),readOnlyRows=actual))
        finally:
            v3_restore.cleanup(call,record,pod)
        require(sql(EVENTS)=="1,3","recovery changed the source")
        print("restored",tag,expected,flush=True)
    services.verify_db(call,record)
    return dict(platform=platform,writer=writer,generation=state["generation"],timeline=fresh["meta"]["timeline"],
                rotated=True,oldAppendRejected=True,liveRows=sql(EVENTS),windows=windows)


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output",type=Path,required=True)
    args=parser.parse_args()
    require(not args.output.exists() and args.output.parent.is_dir(),"choose a fresh report path")
    result={}
    def verify(call,options,journal):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp).resolve()
            with recovery.lock(root):
                result.update(exercise(call,options,journal,root))
    with patch.object(elastic_pg,"IMAGE",OLD):
        # Publish the reviewed offline digests before the first Pod starts.
        # Realtime drain refuses a config-only image identity.
        v3_smoke.run(verify,recovery=True,bind_images=True,register_images=True,
                     version=lab.NEW,extra_data_images=(NEW,))
    with args.output.open("x") as out:
        json.dump(result,out,indent=2)
        out.write("\n")


if __name__=="__main__":
    main()
