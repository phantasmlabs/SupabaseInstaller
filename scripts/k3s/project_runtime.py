"""Project-scoped Manager operations. The socket never accepts a path, command or manifest."""
import os
import re
import secrets

import checkpoint
import project_scaling
import project_starter
import realtime_events
import realtime_pair
import v3_evolve
import v3_recovery
from ssh_deploy import require

REALTIME = {"realtime"+name.capitalize():name for name in
            ("inspect","register","pair","maintenance","resume","single","renew","repair","recover")}
ENVOY = {"envoy"+name.capitalize():name for name in
         ("inspect","stage","configure","switch","rollback","restore")}
ACTIONS = REALTIME | ENVOY


def request(req):
    op=req["operation"]
    deploy=req["action"]=="lifecycleDeploy"
    options={"envoyTotal","envoyIdle"} if op=="envoyConfigure" else set()
    require(op in ACTIONS and req["action"] in ("lifecycleCheck","lifecycleDeploy")
            and set(req)=={"action","operation"} | options | ({"proof"} if deploy else set())
            and (not deploy or ACTIONS[op]!="inspect" and isinstance(req["proof"],str)
                 and re.fullmatch("[0-9a-f]{64}",req["proof"])),
            "invalid managed runtime action")
    if options:
        total,idle=req["envoyTotal"],req["envoyIdle"]
        require(type(total) is int and type(idle) is int and 410<=total<=3600 and 160<=idle<=total,
                "unsupported Functions gateway budget")
    return op,deploy


def realtime(args,call,identity,journal,action):
    root=journal.read()
    r=realtime_pair.operation(root,args.cluster)
    project_starter._bound(args,root)
    realtime_pair.supported(r)
    require(v3_evolve.source_binding(call,r)==root["singleBinding"]
            and root["singleBinding"]["deployment/"+args.project+"-pg"]==identity[1],
            "Realtime source binding changed")
    state=r.get("realtimePair",{})
    interrupted=state and state.get("phase") not in ("paired","maintenance")
    if action!="recover" and not (interrupted and action=="inspect"):
        project_scaling.stable_writer(args,call,root)
    else:
        meter=project_scaling.meter_journal(args)
        receipt=checkpoint.snapshot(meter) if meter.exists() else None
        require((not receipt or receipt["operation"]==args.operation and receipt["phase"] in ("complete","reverted"))
                and call("get","--raw=/readyz/etcd").strip()==b"ok","control plane or meter is not stable")
    if action=="register":
        require("realtimePair" not in r,"register replay before changing Realtime membership")
        v3_recovery.verify_bound_writer(call,v3_recovery.source(call,r))
        plan=realtime_events.install(call,root)
        registered=plan["action"]=="installed"
        def apply():
            realtime_events.install(call,root,plan["sha256"],lambda:journal.read()==root)
            return "single"
    else:
        plan=realtime_pair.execute(call,journal,args.cluster,action)
        registered=realtime_events.present(call,r)
        if action not in ("inspect","single","recover"):
            require(registered,"register event replay first")
        def apply():
            result=realtime_pair.execute(call,journal,args.cluster,action,plan["sha256"])
            live=realtime_pair.operation(journal.read(),args.cluster)
            v3_recovery.verify_bound_writer(call,v3_recovery.source(call,live))
            require(not registered or realtime_events.present(call,live),"event log changed")
            return result["phase"]
    info=dict(phase=state.get("phase","single"),members=sorted(plan.get("members",{})),
              registered=registered,parked=bool(state.get("parked")))
    if "idleCDC" in plan:
        info["idleCDC"]=True
    if state.get("expires"):
        info["expires"]=state["expires"]
    count=0 if action=="inspect" or action=="register" and registered else 1
    return info,count,plan["sha256"],apply


class MemberJournal:
    """Only the reserved Realtime subrecord may change under the existing lease."""
    def __init__(self,lease):
        self.lease=lease

    def check(self):
        require(self.lease.intent and self.lease.pair,"missing Realtime controller reservation")
        self.lease.check()

    def read(self):
        self.check()
        root=self.lease.journal.read()
        require(root.pop("runtimeMaintenance")==self.lease.intent,"maintenance owner changed")
        return root

    def write(self,root):
        from copy import deepcopy
        before=self.read()
        after=deepcopy(root)
        for obj in (before,after):
            obj["evolution"]["ha"].pop("realtimePair",None)
        require(before==after,"unrelated journal change")
        self.lease.journal.write(dict(root,runtimeMaintenance=self.lease.intent))
        self.check()


def protected(args,call,identity,req,path,op,deploy):
    import runtime_topology as runtime
    with (checkpoint.runtime_transaction(path) if deploy else checkpoint.runtime_preview(path)) as journal:
        root=journal.read()
        lease=runtime.Lease(call,journal,root)
        require(lease.pair and lease.armed,"paired controller required")
        info,count,pin,_=realtime(args,call,identity,journal,REALTIME[op])
        proof=realtime_pair.digest([op,identity,pin,info,count,lease.pin])
        lease.check()
        require(runtime.same_observation(root,journal.read()),"controller journal changed")
        if not deploy:
            return dict(operation=op,count=count,review=info,proof=proof)
        require(count and secrets.compare_digest(proof,req["proof"]),"Realtime approval expired")
        lease.begin(root)
        reserved=MemberJournal(lease)
        view=reserved.read()
        action=REALTIME[op]
        if action=="register":
            realtime_events.install(call,view,pin,lambda:reserved.read()==view)
            phase="single"
        else:
            try:
                phase=realtime_pair.execute(call,reserved,args.cluster,action,pin)["phase"]
            except Exception:
                # An idle wake has no membership transaction to resume. Do not
                # strand the election controller on a stale preview or RPC timeout.
                # finish() still needs the original lease, writer and sync proof.
                if action=="repair" and info.get("idleCDC") and reserved.read()==view:
                    lease.finish()
                raise
        live=realtime_pair.operation(reserved.read(),args.cluster)
        v3_recovery.verify_bound_writer(call,v3_recovery.source(call,live))
        require((not info["registered"] and action!="register") or realtime_events.present(call,live),
                "Realtime replay log changed")
        lease.finish()
        return dict(operation=op,count=count,review=dict(phase=phase))


def handle(args,call,identity,req):
    op,deploy=request(req)
    path=project_starter._state(args)
    require(path.is_dir() and path.resolve()==path and os.access(path,os.W_OK),"missing writable project journal")
    require(identity[0]==args.namespace_uid and identity[2]==args.operation,"wrong project")
    if op in ENVOY:
        import envoy_release
        return envoy_release.handle(args,call,identity,req,path)
    snapshot=checkpoint.snapshot(path)
    require(isinstance(snapshot,dict),"missing project checkpoint")
    if snapshot.get("pairedController"):
        if op=="realtimePair":
            # Each request owns its transport. Re-read every guard, including
            # under reservation. Exec, dry runs and writes still use kubectl.
            import compute_reads
            call=compute_reads.inventory_client(call,args.namespace,args.project)
        return protected(args,call,identity,req,path,op,deploy)
    with checkpoint.locked(path,reader_journal=True) as journal:
        current=journal.read()
        require(isinstance(current,dict) and "pairedController" not in current,"controller changed before Realtime action")
        info,count,pin,apply=realtime(args,call,identity,journal,REALTIME[op])
        proof=realtime_pair.digest([op,identity,pin,info,count])
        result=dict(operation=op,count=count,review=info)
        if not deploy:
            return dict(result,proof=proof)
        require(count and secrets.compare_digest(proof,req["proof"]),"Realtime approval expired")
        phase=apply()
        # Return only the verified outcome. Do not expose prior peers as current.
        return dict(operation=op,count=count,review=dict(phase=phase))
