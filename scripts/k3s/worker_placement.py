"""Host-only reviewed placement of a registered Worker. No new Manager permission."""
from copy import deepcopy
import os
from installer_host import digest, need, encode
import project_balance as balance
import project_scaling
import v3_dual
import worker_change as change
import worker_executor as writer
import worker_guard as guard
import worker_ledger as ledger
import worker_services as services

ROLES=("rest","functions","auth","storage")


def proposal(r,dep,role,seats):
    spec=dep["spec"]
    pod=spec["template"]["spec"]
    need(role in ROLES and len(seats)==2 and dep["metadata"]["name"]==r["name"]+"-"+role
         and spec["replicas"]==1 and not spec.get("paused") and pod["nodeName"]==seats[0]["name"]
         and not pod.get("affinity") and not pod.get("nodeSelector")
         and balance.MARK not in dep["metadata"]["annotations"],"expected original singleton")
    want=deepcopy(dep)
    ops=[]
    if role in v3_dual.LIMITS:
        want["spec"]=v3_dual._desired(r,spec,role,True)
    else:
        need(all(pod.get(k)==v for k,v in balance._layout(dep,seats[:1]).items())
             and spec["strategy"]==dict(type="RollingUpdate",rollingUpdate=dict(maxSurge=1,maxUnavailable=0)),
             "foreign application policy")
        next_pod=want["spec"]["template"]["spec"]
        next_pod.pop("nodeName")
        next_pod.update(balance._layout(dep,seats))
        want["spec"]["replicas"]=2
        mark=encode(seats).decode()
        want["metadata"]["annotations"][balance.MARK]=mark
        ops.append(dict(op="add",path=balance.PATH,value=mark))
    ops.append(dict(op="replace",path="/spec",value=want["spec"]))
    return dict(want=want,ops=ops)


def stable(assets,role):
    value=deepcopy(assets)
    del value["versions"][role]
    if role=="functions":
        del value["functions"]["template"]
    return digest(value)


def inspect(call,args,r,role,seats,dep):
    import runtime_catalog
    balance._nodes(call,args,seats)
    change.no_autoscaler(call,dep)
    need(balance._healthy(dep) and balance._endpoints(call,dep["metadata"]["name"],seats[:dep["spec"]["replicas"]]),
         "unavailable application endpoint")
    if role in v3_dual.LIMITS:
        need(services.deployment(call,r,role)==dep,"service changed")
        services.writer_check(call,r)
        return services.inspect(call,r,dep,role,True)[0]
    svc=balance._get(call,args,"service",role)
    need(svc["spec"]["type"]=="ClusterIP" and svc["spec"]["selector"]==dep["spec"]["selector"]["matchLabels"]
         and not svc["spec"].get("publishNotReadyAddresses"),"unexpected application route")
    c,=dep["spec"]["template"]["spec"]["containers"]
    need(c["name"]==role and c["image"]==runtime_catalog.application(call,dep,role),"unknown application")
    if role=="functions":
        change.capacity_check(call,r,dep,dep)
        return change.route(call,r,dep,dual_seats=seats if dep["spec"]["replicas"]==1 else None)
    balance._budget({role:(dep,None)},2)
    return dict(service=digest([svc["metadata"]["uid"],svc["spec"]]),image=c["image"])


def migrate(files,scope,event,role,check,approval=None):
    need(role in ROLES and scope["protocol"]==2 and event["action"]=="grant" and event["permissions"],
         "registered project Worker required")
    log=ledger.Ledger(files,scope)
    scope=log.effective(scope)
    with guard.project(scope,exclusive=True) as (args,call,root,r):
        writer.steady(args,call,root,r)
        layout=r["identity"]
        need(root["pairedController"] and layout["starterRole"]=="mixed" and layout["witness"]
             and layout["app"]==layout["db"] and len(layout["replicas"])==1,"registered mixed voters required")
        seats=[layout["db"],*layout["replicas"]]
        state,capture=writer.read_state(scope,call,r)
        need(log.current==state and capture.get("tenant")==log.tenant,"unregistered Worker change")
        dep=balance._get(call,args,"deployment",role)
        m=dep["metadata"]
        need(capture["assets"]["versions"][role]==dict(uid=m["uid"],generation=m["generation"],
             template=digest(dep["spec"]["template"]),annotations=m["annotations"]),"source version changed")
        plan=proposal(r,dep,role,seats)
        marker=ledger.signature(log.secret,b"worker-placement-v1",[log.pin,log.head,event,role,seats,change.signature(dep),m["resourceVersion"]])
        plan["want"]["metadata"]["annotations"][change.RELEASE]=marker
        plan["ops"].append(dict(op="add",path="/metadata/annotations/"+change.RELEASE.replace("/","~1"),value=marker))
        sources={name:digest(obj) for name,(obj,_) in capture["maps"].items()}
        route=inspect(call,args,r,role,seats,dep)
        change.budgets(call,seats,plan["want"])
        project_scaling.check_database(call,r["database"]["failover"]["primary"])
        change.probes(call,r,scope["target"])
        change.patch(call,dep,plan,dry=True)
        review=dict(kind="placement",name=role,head=log.head,grant=digest(event),scope=log.pin,seats=seats,
                    before=1,after=2,generation=m["generation"],rollout=int(m["annotations"][change.REVISION])+1,
                    source=capture["source"],references=sources,route=route,version=m["resourceVersion"],
                    original=change.signature(dep),target=change.signature(plan["want"]),
                    stable=stable(capture["assets"],role),revision=state["revision"])
        check()
        proof,expires=ledger.approval(log.secret,review,approval)
        if approval is None:
            return dict(role=role,nodes=seats,approval=proof,expires=expires)
        call,r,current,again=writer.revalidate(scope,args,check)
        need(current==state and again.get("tenant")==log.tenant and
             inspect(call,args,r,role,seats,dep)==route and balance._get(call,args,"deployment",role)==dep,
             "deployment or grant changed before placement")
        change.budgets(call,seats,plan["want"])
        guard.before_write(scope,args,call,root)
        ledger.approval(log.secret,review,approval)
        check()
        log.begin(review,proof)
        source=capture["maps"][capture["source"]][0]
        log.prepare(source)
        guard.before_write(scope,args,call,root)
        change.patch(call,dep,plan,dry=False)
        call("rollout","status","deployment/"+m["name"],"--timeout=120s",timeout=135)
        after,evidence=verify(scope,args,root,event,log,review,check)
        log.finish(after,evidence)
        need(ledger.Ledger(files,scope).current==after,"placement receipt missing")
        return dict(role=role,revision=after["revision"],verified=True)


def verify(scope,args,root,event,log,review,check):
    """Also used after an interrupted response. Never reissue the Deployment patch."""
    role=review["name"]
    call,r,after,result=writer.revalidate(scope,args,check)
    seats=[r["identity"]["db"],*r["identity"]["replicas"]]
    need(role in ROLES and review["grant"]==digest(event) and review["head"]==log.head
         and review["scope"]==log.pin and review["seats"]==seats and event["action"]=="grant",
         "placement authorization changed")
    live=balance._get(call,args,"deployment",role)
    meta=live["metadata"]
    need(change.signature(live)==review["target"] and meta["generation"]-review["generation"] in (1,2)
         and meta["annotations"][change.REVISION]==str(review["rollout"])
         and result["assets"]["versions"][role]==dict(uid=meta["uid"],generation=meta["generation"],
              template=digest(live["spec"]["template"]),annotations=meta["annotations"])
         and stable(result["assets"],role)==review["stable"] and result.get("tenant")==log.tenant
         and result["source"]==review["source"] and after["functions"]==log.current["functions"]
         and {key:digest(obj) for key,(obj,_) in result["maps"].items()}==review["references"]
         and after["revision"]==log.current["revision"],"unreviewed placement or asset change")
    final=inspect(call,args,r,role,seats,live)
    need(all(final[k]==review["route"][k] for k in ("service","image")),"route or image changed")
    change.probes(call,r,scope["target"])
    guard.before_write(scope,args,call,root)
    check()
    need(balance._get(call,args,"deployment",role)==live and writer.read_state(scope,call,r)[0]==after,
         "concurrent change after placement")
    source=result["maps"][result["source"]][0]
    return after,dict(configUID=source["metadata"]["uid"],source=digest(source),
                      target=change.signature(live),grant=digest(event),route=final)


def run(files,manifest,role,approval,*,action="place-dual"):
    fd=files.lock(True)
    try:
        pin=guard.trusted(files.home/"ready",private=True).read_text()
        scope=files.read_scope(pin)
        event=files.access(pin)
        active=files.confirmed(pin)
        peer=guard.manager_peer(scope)
        need(scope["manifest"]==manifest and active["active"]["services"][guard.units.MANAGER]==peer[2],
             "unregistered placement executor")
        def check():
            files.verify_files(scope)
            guard.check_inputs(scope)
            need(guard.manager_peer(scope)==peer,"Manager instance changed")
            guard.check_gateway(event)
            need(files.read_scope(pin)==scope and files.access(pin)==event and files.confirmed(pin)==active,
                 "Worker authorization changed")
        check()
        if action in ("prepare-topology","confirm-topology"):
            import worker_topology
            return worker_topology.transition(files,scope,event,role,check,approval,action=="confirm-topology")
        return migrate(files,scope,event,role,check,approval)
    finally:
        os.close(fd)
