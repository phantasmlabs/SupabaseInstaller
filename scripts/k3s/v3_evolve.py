"""Journaled online expansion of an opt-in V3 single writer."""
import argparse
import base64
import json
from pathlib import Path
import secrets
import sys
from types import SimpleNamespace
import checkpoint
import core_pg
import db_promote
import elastic_pg as pg
import release
import v3
import v3_apps
import v3_audit
import v3_backup
import v3_expand
import v3_move
import v3_pool
import v3_relocate
from compute import require


class Target:
    """Both terms use the original lock. Never rewrite the install binding."""
    def __init__(self,root):
        self.root=root

    def read(self):
        return self.root.read()["evolution"]["ha"]

    def write(self,data):
        r=self.root.read()
        e=r["evolution"]
        require(all(data[k]==e["ha"][k] for k in ("identity","operation","name","namespace","cluster","keysUID")),
                "changed HA binding")
        e["ha"]=data
        self.root.write(r)


def active(root):
    record=root.read()
    if record and record.get("evolution",{}).get("phase")=="complete":
        return Target(root)
    return root


def _get(call,r,ref):
    obj=json.loads(call("get",ref,"-o","json"))
    m=obj["metadata"]
    require(not m.get("deletionTimestamp") and m["annotations"][pg.OWNER]==r["operation"],"foreign resource")
    return obj


def source_binding(call,r):
    name=r["name"]
    refs=["secret/"+name+"-"+k for k in ("pg-keys","s3","api","auth-keys","storage-keys","realtime-keys")]
    refs+=["service/"+name+"-"+k for k in ("pg",*v3_relocate.ROLES)]
    refs.append("deployment/"+name+"-pg")
    objects=json.loads(call("get",*refs,"-o","json"))["items"]
    bindings={}
    for obj in objects:
        m=obj["metadata"]
        key=obj["kind"].lower()+"/"+m["name"]
        require(m["annotations"][pg.OWNER]==r["operation"] and not m.get("deletionTimestamp")
                and (obj["kind"]!="Secret" or obj.get("immutable")),"input ownership changed")
        bindings[key]=m["uid"]
    require(set(bindings)==set(refs) and bindings[refs[0]]==r["keysUID"],"missing source bindings")
    return bindings


def _guard(call,r):
    layout=r["identity"]
    require(layout.get("single") and r.get("installed"),"requires installed V3 single")
    for ref,uid in (("namespace/kube-system",layout["cluster"]),("namespace/"+r["namespace"],layout["namespaceUID"]),
                    ("node/"+layout["db"]["name"],layout["db"]["uid"])):
        require(json.loads(call("get",ref,"-o","json"))["metadata"]["uid"]==uid,"source identity changed")
    require(source_binding(call,r)==r["singleBinding"],"service or credential replaced")
    name=r["name"]+"-pg"
    dep=_get(call,r,"deployment/"+name)
    svc=_get(call,r,"service/"+name)
    keys=_get(call,r,"secret/"+name+"-keys")
    spec=dep["spec"]["template"]["spec"]
    require(dep["spec"]["replicas"]==1 and spec["nodeName"]==layout["db"]["name"] and
            svc["spec"]["selector"]=={"sbi-v3-database":r["operation"]} and
            keys["metadata"]["uid"]==r["keysUID"] and keys["immutable"],"database binding changed")
    system=core_pg.sql(call,name,"supabase_admin","SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()")
    require(system.isdigit(),"not primary")
    writer=dict(primary=name,uid=dep["metadata"]["uid"],serviceUID=svc["metadata"]["uid"],anchor=layout["db"],
                generation=0,path=str(pg.ROOT/r["operation"]),system=system)
    require(spec["volumes"][0]["hostPath"]["path"]==writer["path"],"storage changed")
    return writer,{k:base64.b64decode(v,validate=True) for k,v in keys["data"].items()}


def _rules(call,r,mode):
    source=r["identity"]
    target=r["evolution"]["ha"]["identity"]
    rules=v3.client_rules(source) if mode=="single" else v3.client_rules(target)+target["replicationHBA"]+v3.read_rules(target)
    if mode=="both":
        rules+=v3.client_rules(source)[-1:]
    call("exec","-i","deployment/"+r["name"]+"-pg","-c","postgres","--","sh","-ec",r"""
set -eu
cd /store
test "$(cat owner)" = "$OWNER"
umask 077
cat > v3-next
mv v3-next v3-rules
sync
""",body=("\n".join(rules)+"\n").encode())


def _gate(call,r,freeze):
    v3_move.gate(SimpleNamespace(call=call,old=r["name"]+"-pg",user="supabase_admin"),freeze)


def phase(journal,value):
    r=journal.read()
    r["evolution"]["phase"]=value
    journal.write(r)
    print("evolution",value,file=sys.stderr,flush=True)


def _rest_ready(call, name):
    # Deployment status can still reflect the probe before the write freeze.
    # Check every live PostgREST admin endpoint after database reconnect.
    selector = "app.kubernetes.io/instance="+name+",app.kubernetes.io/component=rest"
    def probe():
        try:
            pods = json.loads(call("get","pods","-l",selector,"-o","json"))["items"]
            current = [p for p in pods if not p["metadata"].get("deletionTimestamp")]
            if not current:
                return False
            for p in current:
                meta = p["metadata"]
                if not any(c["type"]=="Ready" and c["status"]=="True" for c in p["status"].get("conditions",[])):
                    return False
                call("get", "--raw=/api/v1/namespaces/"+meta["namespace"]+"/pods/"+meta["name"]+":3001/proxy/ready",timeout=5)
            return True
        except (ValueError,RuntimeError,TimeoutError):
            return False
    core_pg.wait(probe)
    call("rollout", "status", "deployment/"+name+"-rest", "--timeout=120s")


def rollback(call,journal):
    r=journal.read()
    e=r["evolution"]
    if e["phase"]=="cancelled":
        return
    require(e["phase"] not in ("committed","complete"),"cannot discard committed synchronous protection")
    require(_guard(call,r)[0]==e["writer"],"writer changed")
    if e["phase"]!="undo":
        e["undoFrom"]=e["phase"]
        e["phase"]="undo"
        journal.write(r)
    if e["undoFrom"]!="backup":
        v3_expand.undo(call,e["ha"],Target(journal))
        _rules(call,r,"both")
        _gate(call,r,False)
        if e["undoFrom"] in ("apps","freeze") and not e["ha"]["identity"].get("starterRole"):
            v3_relocate.move(call,r,e["ha"]["identity"],e["bindings"],rollback=True)
        _rules(call,r,"single")
        _gate(call,r,False)
    if e["undoFrom"] in ("apps","freeze"):
        v3_apps.wait_tenant(call,r["name"],consecutive=3)
        if e["ha"]["identity"].get("starterRole"):
            _rest_ready(call,r["name"])
    phase(journal,"cancelled")


def advance(call,journal):
    r=journal.read()
    e=r["evolution"]
    h=e["ha"]
    target=h["identity"]
    if target.get("starterRole"):
        import starter_evolve
        starter_evolve.guard(call,target,r["operation"],allow_pair=True)
    writer,data=_guard(call,r)
    require(writer==e["writer"],"original database changed")
    step=e["phase"]
    if step=="backup":
        source=dict(h,database=dict(failover=writer,replication=dict(identity=dict(system=writer["system"]))))
        e["backup"]=v3_backup.backup(call,source,e["id"])
        journal.write(r)
        phase(journal,"prepare")
    elif step=="prepare":
        _rules(call,r,"both")
        _gate(call,r,False)
        v3_expand.prepare(call,h,Target(journal),data)
        phase(journal,"freeze" if target.get("starterRole") else "apps")
    elif step=="apps":
        v3_relocate.move(call,r,target,e["bindings"])
        phase(journal,"freeze")
    elif step=="freeze":
        _gate(call,r,True)
        before=v3_audit.snapshot(call,h,writer["primary"])
        v3_expand.activate(call,h,Target(journal),data)
        after=v3_audit.snapshot(call,h,writer["primary"])
        require(before["system"]==after["system"]==writer["system"]==e["backup"]["system"]
                and before["tables"]==after["tables"] and before["timeline"]==after["timeline"]==e["backup"]["timeline"]
                and db_promote._lsn(e["backup"]["endLSN"])<=db_promote._lsn(before["flush"])
                <=db_promote._lsn(h["database"]["replication"]["verifiedLSN"])<=db_promote._lsn(after["flush"]),
                "unexpected changes during synchronous activation")
        _rules(call,r,"target")
        e["audit"]=after
        h["installed"]=True
        e["phase"]="committed"
        journal.write(r)
    elif step=="committed":
        require(core_pg.sql(call,writer["primary"],"supabase_admin","SHOW synchronous_standby_names")==core_pg.SYNC,
                "synchronous protection missing")
        _gate(call,r,False)
        if target.get("readers"):
            import v3_reads
            v3_reads.install(call,h,data)
        v3_apps.wait_tenant(call,r["name"],consecutive=3)
        if target.get("starterRole"):
            _rest_ready(call,r["name"])
        phase(journal,"complete")
    else:
        raise ValueError("unknown evolution phase")


def resume(call,journal):
    while True:
        step=journal.read()["evolution"]["phase"]
        if step in ("cancelled","complete"):
            return dict(stage=step)
        if step=="undo":
            rollback(call,journal)
            continue
        try:
            advance(call,journal)
        except Exception:
            if journal.read()["evolution"]["phase"] not in ("committed","complete"):
                rollback(call,journal)
            raise


def begin(journal,r,target,bindings,writer):
    """The two expansion paths inherit the same deployed builds and original rollback points."""
    old=r.get("evolution")
    require(not old or old["phase"]=="cancelled","another evolution is already registered")
    if old and old.get("backup"):
        r.setdefault("rollbackPoints",[]).append(old["backup"])
    h={k:r[k] for k in ("operation","name","namespace","keysUID")}
    if "runtimePostgres" in r:
        h["runtimePostgres"]=pg.reviewed_image(r)
    if "runtimeApps" in r:
        require(r["runtimeApps"]["phase"] in ("complete","reverted"),"application release in progress")
        h["runtimeApps"]=r["runtimeApps"]
    h.update(identity=target,cluster=target["cluster"])
    if target.get("readers"):
        import v3_route
        v3_route.pin_proxy(h)
    r["evolution"]=dict(ha=h,phase="backup",id="expand-"+secrets.token_hex(8),bindings=bindings,writer=writer)
    journal.write(r)


def run(call,args,journal,preview=False):
    target=v3.plan(call,args)
    r=journal.read()
    require(r and r["name"]==args.name and r["namespace"]==args.namespace and target.get("replicas")
            and r["identity"].get("single") and all(target[k]==r["identity"][k]
                for k in ("db","cluster","namespaceUID","config","origin")),"unexpected source or destination")
    require(_get(call,r,"secret/"+args.name+"-s3")["data"]==v3.services.shared_files(args.s3_files),"storage inputs changed")
    old=r.get("evolution")
    if old and old["phase"]!="cancelled":
        require(old["ha"]["identity"]==target,"different evolution already recorded")
        return dict(stage=old["phase"]) if preview else resume(call,journal)
    writer,_=_guard(call,r)
    require(not core_pg.sql(call,writer["primary"],"supabase_admin","SHOW synchronous_standby_names"),"unexpected synchronous topology")
    bindings=v3_relocate.capture(call,r,target)
    if preview:
        result=dict(stage="preview",source=r["identity"]["db"],target=target,freeze=True)
        if "splitTemplate" in bindings["deployment/"+args.name+"-rest"]:
            result["restPool"] = dict(before=8, after=v3_pool.POOL_SIZES["authenticator"])
        return result
    begin(journal,r,target,bindings,writer)
    return resume(call,journal)


def recover(argv):
    p=argparse.ArgumentParser(allow_abbrev=False)
    p.add_argument("action",choices=("resume","rollback"))
    p.add_argument("--state",type=Path,required=True)
    p.add_argument("--authorize-cluster",required=True)
    p.add_argument("--kubeconfig",required=True)
    a=p.parse_args(argv)
    require(a.state.is_absolute(),"absolute state required")
    with checkpoint.locked(a.state,reader_journal=True) as journal:
        r=journal.read()
        require(r and r.get("evolution") and r["identity"]["cluster"]==a.authorize_cluster,"no matching operation")
        call=release.kubectl(a.kubeconfig,r["namespace"])
        return (resume if a.action=="resume" else rollback)(call,journal)
