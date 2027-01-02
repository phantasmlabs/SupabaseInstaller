"""Host-only topology approvals. No changes to grants, running services or the original scope."""
from copy import deepcopy
import hmac

import checkpoint
import db_promote
from installer_host import digest, need, encode, decode, publish, trusted
import mixed_topology
import project_health
import realtime_pair
import runtime_topology
import v3_apps
import v3_dual
import worker_change as change
import worker_executor as writer
import worker_guard as guard
import worker_ledger as ledger
import worker_services as services


def pool_transition(action,capture,confirm):
    """Predict both views from one read. Only the template-owned pool may differ."""
    settings,functions=capture["projectionInputs"]
    key="realtime.databasePoolSize"
    before,after=ledger.POOL_TRANSITIONS[action]
    need(settings["values"].get(key)==(after if confirm else before),
         "unexpected Realtime database pool")
    def projected(value):
        updated=dict(settings,values={**settings["values"],key:value})
        return digest([updated,functions])
    return dict(before=before,after=after,origin=projected(before),target=projected(after))


def target_spec(r,dep,role,action):
    spec=deepcopy(dep["spec"])
    if action=="pair":
        need(role=="realtime" and not r.get("realtimePair"),"already paired")
        return realtime_pair.paired_template(r,spec)
    if action=="single":
        need(role=="realtime" and spec==r["realtimePair"]["dual"],"not the registered pair")
        return r["realtimePair"]["single"]
    need(action=="election" and role in ("rest","auth","storage"),"unknown handoff")
    template=spec["template"]
    winner,=r["database"]["failover"]["receiverNames"]
    template["metadata"].setdefault("annotations",{})["supabase-manager.io/writer"]=winner
    for edit in v3_apps.probe_edits(role,r["identity"],template["spec"]):
        _,_,_,_,_,index,key,field=edit["path"].split("/")
        template["spec"]["containers"][int(index)][key][field]=edit["value"]
    return spec


def expected(call,r,assets,action):
    result=deepcopy(assets)
    targets={}
    for role in (("rest","auth","storage") if action=="election" else ("realtime",)):
        dep=v3_dual.owned(call,r,"deployment",r["name"]+"-"+role)
        meta=dep["metadata"]
        version=result["versions"][role]
        need(version==dict(uid=meta["uid"],annotations=meta["annotations"],generation=meta["generation"],
             template=digest(dep["spec"]["template"])),"deployment changed during topology review")
        spec=target_spec(r,dep,role,action)
        version["template"]=digest(spec["template"])
        version["annotations"][change.REVISION]=str(int(meta["annotations"][change.REVISION])+1)
        # Deployment controller may update its revision annotation in a separate generation.
        targets[role]=[digest(spec),version.pop("generation")+(1 if action=="election" else 2)]
    return digest(result),targets


def matching(call,r,assets,plan):
    result=deepcopy(assets)
    for role,(spec,generation) in plan["targets"].items():
        dep=v3_dual.owned(call,r,"deployment",r["name"]+"-"+role)
        version=result["versions"][role]
        meta=dep["metadata"]
        need(version==dict(uid=meta["uid"],annotations=meta["annotations"],generation=meta["generation"],
             template=digest(dep["spec"]["template"])) and digest(dep["spec"])==spec and
             version.pop("generation") in (generation,generation+1),"unexpected rollout or identity")
    need(digest(result)==plan["assets"],"non-topology asset changed")


def invariant(root,action):
    data=deepcopy(root)
    r=runtime_topology.active(data)
    if action=="election":
        pair=r["realtimePair"]
        need(pair["phase"]=="paired","expected registered Realtime peers")
        for key in ("before","rules"):
            del pair[key]
        del pair["proof"]["primary"]
        s=r["database"]["failover"]
        for key in ("generation","anchor","followers","primary","selector","path","uid","receiverNames",
                    "armed","nextReceivers","fenceUID","winner","leader","remaining","newPath","flush",
                    "retiring","external","suspected"):
            s.pop(key,None)
    else:
        r.pop("realtimePair",None)
        del r["database"]["failover"]["armed"]["floor"]
    return digest(data)


def controller(call,args,root,r):
    member=project_health.controller(call,root,r,{})
    with checkpoint.runtime_preview(guard.project_starter._state(args)) as lease:
        need(runtime_topology.same_observation(root,lease.read()),"changed local controller")
        return digest([lease.controller_pin(),runtime_topology.controller_scope(member)[0]])


def verify_term(plan,call,root,r):
    s=mixed_topology.writer(r)
    proof=mixed_topology.election(call,r)
    action=plan["name"]
    need(invariant(root,action)==plan["invariant"] and
         db_promote._lsn(s["armed"]["floor"])>=db_promote._lsn(plan["floor"]),"unexpected topology or WAL")
    if action=="election":
        need(s["generation"]==plan["generation"]+1 and s["armed"]["timeline"]>plan["timeline"]
             and s["uid"]==plan["candidate"] and proof["primary"]==plan["writer"] and
             db_promote._lsn(plan["floor"])<=db_promote._lsn(s["flush"])<=db_promote._lsn(s["armed"]["floor"]),
             "election does not follow the approved term")
    else:
        need((action=="pair" and r["realtimePair"]["phase"]=="paired") or
             (action=="single" and "realtimePair" not in r),"wrong membership transition")


def observe_target(scope):
    """Compute a candidate pin only for the read-only confirmation transaction."""
    args=guard.arguments(scope)
    path=guard.project_starter._state(args)
    call,_,_=guard.cluster_join._cluster(args)
    with checkpoint.runtime_preview(path) as lease:
        root=lease.read()
        r=runtime_topology.active(root)
        health=project_health.sample(args,call,root)
        return guard.standard.topology_pin(call,root,r,health,lease)


def transition(files,scope,event,action,check,approval,confirm):
    need(action in ledger.TOPOLOGY_ACTIONS and scope["protocol"]==2 and
         event["action"]=="grant" and event["permissions"],"registered Worker required")
    log=ledger.Ledger(files,scope,inspect_pending=confirm)
    if log.pending:
        need(log.pending["review"]["kind"]=="topology","other pending Worker write")
        need(log.pending["review"]["name"]==action,"different pending topology approval")
    scope=log.effective(scope)
    path=files.home/("topology-"+log.head+"-"+action)
    if confirm:
        doc=decode(trusted(path,private=True).read_bytes())
        plan=doc["plan"]
        need(hmac.compare_digest(doc["mac"],ledger.signature(log.secret,b"worker-topology-v1",plan))
             and plan["scope"]==log.pin and plan["head"]==log.head and plan["grant"]==digest(event)
             and plan["origin"]==scope["journal"] and plan["name"]==action,"unregistered topology approval")
        if log.pending:
            need(log.pending["review"]==plan,"different pending topology approval")
        scope=dict(scope,journal=observe_target(scope))
    with guard.project(scope,exclusive=True) as (args,call,root,r):
        need(root["pairedController"] and r["identity"]["witness"],"witness required")
        writer.steady(args,call,root,r)
        s=mixed_topology.writer(r)
        state,capture=writer.read_state(scope,call,r)
        need(capture.get("tenant")==log.tenant and all(state[k]==log.current[k] for k in
             ("functions","revision")),"configuration, function or tenant drift")
        pool=None
        if action in ledger.POOL_TRANSITIONS and (not confirm or "poolTransition" in plan):
            pool=pool_transition(action,capture,confirm)
            need(pool["origin"]==log.current["projection"] and
                 (not confirm or pool==plan["poolTransition"] and state["projection"]==pool["target"]),
                 "unapproved Realtime projection change")
        else:
            need(state["projection"]==log.current["projection"],"configuration drift")
        refs={n:digest(obj) for n,(obj,_) in capture["maps"].items()}
        ctl=controller(call,args,root,r)
        source=capture["maps"][capture["source"]][0]
        row=services.tenant(call,r)
        if not confirm:
            need(state==log.current and (action!="election" or r["realtimePair"]["phase"]=="paired"),
                 "unverified Worker baseline")
            assets,targets=expected(call,r,capture["assets"],action)
            plan=dict(kind="topology",head=log.head,scope=log.pin,grant=digest(event),name=action,
                      origin=scope["journal"],controller=ctl,invariant=invariant(root,action),
                      writer=s["uid"],generation=s["generation"],timeline=s["armed"]["timeline"],
                      candidate=s["armed"]["uids"][s["receiverNames"][0]],revision=state["revision"],
                      assets=assets,targets=targets,tenant=digest(row),source=capture["source"],references=refs)
            if pool:
                plan["poolTransition"]=pool
            review=plan
        else:
            need(ctl==plan["controller"] and refs==plan["references"] and capture["source"]==plan["source"]
                 and digest(row)==plan["tenant"],"controller, tenant or source changed")
            verify_term(plan,call,root,r)
            matching(call,r,capture["assets"],plan)
            rt={}
            if log.realtime:
                dep=services.deployment(call,r,"realtime")
                route,seat,live=services.inspect(call,r,dep,"realtime")
                seed=services.recovery.proof(call,r,dep,seat,route,live,recovering=False)
                need(row==live and all(seed[k]==log.realtime["seed"][k] for k in
                     ("attributes","extension","version","created","default")),"changed Realtime seed")
                rt=dict(seed=seed,route=route,seat=seat)
            evidence=dict(grant=digest(event),configUID=source["metadata"]["uid"],source=digest(source),
                          journal=scope["journal"],writer=s["anchor"]["name"],target=digest(state),realtime=rt)
            review=[plan,state,evidence,log.pending,log.saved]
        guard.before_write(scope,args,call,root)
        check()
        token,expires=ledger.approval(log.secret,review,approval)
        if not approval:
            return dict(action=action,approval=token,expires=expires,confirm=confirm,head=log.head)
        current,again=writer.read_state(scope,call,r)
        need(current==state and services.tenant(call,r)==row and
             {n:digest(obj) for n,(obj,_) in again["maps"].items()}==refs and
             controller(call,args,root,r)==ctl,"concurrent topology change")
        if confirm:
            matching(call,r,again["assets"],plan)
        else:
            need(expected(call,r,again["assets"],action)==(assets,targets),"changed topology plan")
        guard.before_write(scope,args,call,root)
        check()
        ledger.approval(log.secret,review,token)
        if not confirm:
            plan=dict(plan,floor=s["armed"]["floor"])
            publish(path,encode(dict(plan=plan,mac=ledger.signature(log.secret,b"worker-topology-v1",plan))))
        else:
            if not log.pending:
                log.begin(plan,token)
            if not log.saved:
                log.prepare(source)
            log.finish(state,evidence)
            accepted=ledger.Ledger(files,files.read_scope(log.pin))
            need(accepted.current==state and accepted.journal==scope["journal"],"missing topology receipt")
        return dict(verified=True,action=action,confirmed=confirm,revision=state["revision"])
