"""Upgrade an already registered Installer metering sidecar without changing its routes."""
import argparse
import base64
from copy import deepcopy
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import sys

if __name__=="__main__":
    sys.path.insert(0,str(Path(__file__).resolve().parent))

import capacity
import checkpoint
import cluster_join
from compute import require
import demand_adapter as adapter
import metrics
import network_review
import project_lifecycle as life
import project_scaling as scaling
import project_services as services
import project_starter
import topology
import v3_recovery

API="v1beta1.custom.metrics.k8s.io"
IMAGE=r"[a-z0-9./:-]+@sha256:[0-9a-f]{64}"


def digest(value):
    return hashlib.sha256(json.dumps(value,sort_keys=True,separators=(",",":")).encode()).hexdigest()


def owned(call,args,kind,key):
    obj=json.loads(call("get",kind+"/"+key,"-o","json"))
    m=obj["metadata"]
    require(m["name"]==key and m.get("namespace")== (None if kind=="apiservice" else args.namespace)
            and m["uid"] and m["resourceVersion"] and not m.get("ownerReferences")
            and not m.get("deletionTimestamp") and m["annotations"][cluster_join.OWNER]==args.operation,
            "Foreign or missing metering resource")
    return obj


def template(spec,image):
    desired=deepcopy(spec)
    container=desired["template"]["spec"]["containers"][1]
    require(container["name"]=="adapter" and re.fullmatch(IMAGE,image),"Digest-pinned adapter required")
    container["image"]=image
    return desired


def config(call,args,root,hosts,*,healthy):
    ns,name=args.namespace,args.project
    ident=name+"-demand"
    adapter.seats(call,args,root,hosts)
    writer=scaling.stable_writer(args,call,root,meter_change=True)
    r=root.get("evolution",{}).get("ha") or root
    require(not r.get("realtimePair"),"Finish Realtime maintenance first")
    verified=v3_recovery.source(call,r)
    v3_recovery.verify_bound_writer(call,verified)
    state=verified["database"]["failover"]
    require(writer==state["primary"],"Writer changed")
    live={k:owned(call,args,k,ident) for k in ("role","rolebinding","serviceaccount","service","secret",
                                              "configmap","poddisruptionbudget","deployment")}
    live["apiservice"]=owned(call,args,"apiservice",API)
    api=live["apiservice"]
    dep=live["deployment"]
    role=live["role"]
    uid=dep["metadata"]["uid"]
    labels=metrics._labels(name,"demand")
    svc=live["service"]
    spec=dep["spec"]
    pod=spec["template"]["spec"]
    network_review.meter_pod(r,pod)
    binding=live["rolebinding"]
    require(role["rules"] in (adapter.rules(name),adapter.rules(name,legacy=True))
            and binding["roleRef"]==dict(apiGroup="rbac.authorization.k8s.io",kind="Role",name=ident)
            and binding["subjects"]==[dict(kind="ServiceAccount",name=ident,namespace=ns)]
            and live["serviceaccount"]["automountServiceAccountToken"] is False,
            "Unexpected metering privileges")
    require(not spec.get("paused") and spec["replicas"]==2 and spec["selector"]==dict(matchLabels=labels)
            and spec["strategy"]==dict(type="RollingUpdate",rollingUpdate=dict(maxSurge=0,maxUnavailable=1))
            and spec["template"]["metadata"]["labels"]==labels and svc["spec"]["selector"]==labels and
            live["poddisruptionbudget"]["spec"]["minAvailable"]==1 and
            live["poddisruptionbudget"]["spec"]["selector"]==dict(matchLabels=labels),"Meter disruption or route drift")
    terms=pod["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
    require(terms==[dict(matchFields=[dict(key="metadata.name",operator="In",values=[host])]) for host in sorted(hosts)]
            and pod["affinity"]["podAntiAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]==[
                dict(labelSelector=dict(matchLabels=labels),topologyKey="kubernetes.io/hostname")],
            "Meter scheduling changed")
    secret=live["secret"]
    cfg=live["configmap"]
    auth=json.loads(call("get","configmap/extension-apiserver-authentication","-n","kube-system","-o","json"))["data"]
    proxy,=json.loads(auth["requestheader-allowed-names"])
    providers=[s["metadata"]["uid"] for s in topology._items(call,"apiservices")
               if s["spec"].get("group")=="custom.metrics.k8s.io"]
    require(providers==[api["metadata"]["uid"]] and secret["immutable"] and cfg["immutable"] and
            json.loads(cfg["data"]["envoy.yaml"])==adapter.config_for(ns,name) and
            api["spec"]["service"]==dict(name=ident,namespace=ns,port=443) and not api["spec"].get("insecureSkipTLSVerify")
            and api["spec"]["caBundle"]==secret["data"]["tls.crt"] and
            base64.b64decode(secret["data"]["deployment"],validate=True)==uid.encode() and proxy and
            base64.b64decode(secret["data"]["proxy.crt"],validate=True)==auth["requestheader-client-ca-file"].encode(),
            "Meter aggregation, certificate or deployment binding changed")
    container=pod["containers"][1]
    apps={k:owned(call,args,"deployment",name+"-"+k) for k in metrics.PORTS}
    env={v["name"]:v for v in container["env"]}
    pins={k.upper()+"_UID":o["metadata"]["uid"] for k,o in apps.items()}
    expected=dict(pins,NAMESPACE=ns,PROJECT=name,PROXY_CN=proxy)
    require(container["imagePullPolicy"]=="Never" and not any(container.get(k) for k in ("command","args","envFrom"))
            and len(container["env"])==len(env)==len(expected)+2 and all(env[k]["value"]==v for k,v in expected.items())
            and env["POD_UID"]["valueFrom"]["fieldRef"]["fieldPath"]=="metadata.uid"
            and env["METER_UID"]["valueFrom"]["secretKeyRef"]==dict(name=ident,key="deployment")
            and all(life._healthy(o) and o["spec"]["selector"]==dict(matchLabels=metrics._labels(name,k))
                    for k,o in apps.items()),"Changed metering targets")
    policies=adapter.policy_inventory(call,args)
    autos=services.controllers(call,apps)
    require(not any(h["spec"]["scaleTargetRef"]["name"]==ident
                    for h in topology._items(call,"horizontalpodautoscalers.autoscaling")),"Metering HPA conflict")
    if healthy:
        require(life._healthy(dep) and [c["status"] for c in api["status"]["conditions"]
                if c["type"]=="Available"]==["True"],"Metering provider not ready")
        adapter.verify_routes(call,ident,labels,hosts,uid,svc["metadata"]["uid"])
    # Only hashes and immutable identifiers enter the receipt. An unrelated
    # change to the sidecar, the rest of the Pod or the route aborts recovery.
    proof=dict(binding=v3_recovery.bind(r),writer=[writer,state["uid"],state.get("generation",0)],
        hosts=hosts,system=verified["database"]["replication"]["identity"]["system"],
        uids={k:o["metadata"]["uid"] for k,o in live.items()},
        workloads={k:services.signature(o) for k,o in apps.items()},
        provider=digest([api["spec"],svc["spec"],binding["subjects"],binding["roleRef"],
                         live["poddisruptionbudget"]["spec"],spec_without_image(spec)]),
        network=digest({k:[o["metadata"]["uid"],o["metadata"]["resourceVersion"],o["spec"]] for k,o in policies.items()}))
    return proof,dep,role,apps,autos


def spec_without_image(spec):
    return template(spec,"reviewed@sha256:"+"0"*64)


def offline(call,hosts,images):
    require(all(re.fullmatch(IMAGE,image) for image in images),"Pin both metering images by digest")
    nodes={n["metadata"]["name"]:n for n in topology._items(call,"nodes")}
    for name,uid in hosts.items():
        n=nodes[name]
        names={tag for row in n["status"]["images"] for tag in row["names"]}
        require(n["metadata"]["uid"]==uid and images<=names,"Missing exact upgrade or rollback image on "+name)


def replace(call,kind,obj,field,value,*,dry=False):
    meta=obj["metadata"]
    tests=[dict(op="test",path="/metadata/"+key,value=meta[key]) for key in ("uid","resourceVersion","annotations")]
    tests+=[dict(op="test",path="/"+field,value=obj[field]),dict(op="replace",path="/"+field,value=value)]
    reply=json.loads(call("patch",kind+"/"+meta["name"],"--type=json","--patch-file=/dev/stdin","-o","json",
                          *(["--dry-run=server"] if dry else []),body=json.dumps(tests).encode()))
    require(reply["metadata"]["uid"]==meta["uid"] and reply["metadata"]["resourceVersion"]
            and reply[field]==value,"Unexpected metering admission result")
    return reply


def targets(autos):
    result={}
    for k,h in autos.items():
        cpu,demand,_=capacity.metric_policy(k,h["spec"]["metrics"])
        # Preserve CPU-only scaling and the actual configured demand targets.
        combined=[capacity.pressure_metric(k,cpu,demand)] if demand else h["spec"]["metrics"]
        result[k]=dict(behavior=h["spec"]["behavior"],prior=h["spec"]["metrics"],combined=combined,
                       frozen=services.paused(h))
    return result


def require_samples(call,args,apps,policies,*,rollback):
    for k,app in apps.items():
        values=policies.get(k,{}).get("prior" if rollback else "combined")
        if values:
            cpu,demand,pressure=capacity.metric_policy(k,values)
        else:
            cpu,demand,pressure=70,None,False
        if rollback and not demand:
            continue
        labels=metrics._labels(args.project,k)
        selector=",".join(key+"="+value for key,value in sorted(labels.items()))
        pods=topology._items(call,"pods","-l",selector)
        require(len(pods)==app["spec"]["replicas"] and all(topology._ready(p) for p in pods),
                "Metering target changed")
        if rollback and not pressure:
            capacity.business_samples(call,args.namespace,args.project,k,pods,capacity.BUSINESS[k][0],labels)
        else:
            # Probe unconfigured roles without installing a new HPA.
            metric=capacity.pressure_metric(k,cpu,demand or 1)["pods"]["metric"]
            rows=capacity.business_samples(call,args.namespace,args.project,k,pods,metric["name"],labels,
                                           metric["selector"]["matchLabels"])
            require(len(set(rows))==1,"Inconsistent CPU and business sample")


def current_image(dep):
    return dep["spec"]["template"]["spec"]["containers"][1]["image"]


def revision(dep):
    m=dep["metadata"]
    return digest([m["uid"],m["generation"],m.get("labels"),dep["spec"],
        {k:v for k,v in m["annotations"].items() if k!="deployment.kubernetes.io/revision"}])


def execute(call,args,root,hosts,journal,action,image=None,approve=None):
    previous=journal.read()
    rollback=action=="rollback"
    fresh=action=="upgrade"
    require(fresh or action in ("finish","rollback"),"Unknown adapter operation")
    require((fresh and image) or (not fresh and not image),"Specify the new image only on upgrade")
    if fresh:
        require(not previous or previous["phase"] in ("complete","reverted"),"Unfinished metering release")
    else:
        require(previous and previous["operation"]==args.operation and
                previous["phase"] not in (("reverted",) if rollback else ("complete","reverted","reverting")),
                "No matching metering release")
    proof,dep,role,apps,autos=config(call,args,root,hosts,healthy=fresh)
    if fresh:
        require(current_image(dep)!=image and re.fullmatch(IMAGE,image),"Expected a new digest-pinned image")
        desired=targets(autos)
        legacy=role["rules"]==adapter.rules(args.project,legacy=True)
        require(not legacy or all(not capacity.metric_policy(k,p["prior"])[2] for k,p in desired.items()),
                "Legacy adapter cannot serve the recorded pressure policy")
        state=dict(operation=args.operation,identity=proof["binding"],phase="prepared",proof=proof,
                   original=current_image(dep),candidate=image,legacy=legacy,policies=desired,
                   deployment=revision(dep),roleVersion=role["metadata"]["resourceVersion"],
                   autos=digest(services.hpa_proof(autos)))
    else:
        state=deepcopy(previous)
    require(proof==state["proof"] and revision(dep)==state["deployment"] and
            role["metadata"]["resourceVersion"]==state["roleVersion"] and digest(services.hpa_proof(autos))==state["autos"],
            "Deployment, metering privileges or autoscaler changed")
    offline(call,hosts,{state["candidate"],state["original"]})
    want=state["original" if rollback else "candidate"]
    grants=adapter.rules(args.project,legacy=rollback and state["legacy"])
    spec=template(dep["spec"],want)
    if role["rules"]!=grants:
        replace(call,"role",role,"rules",grants,dry=True)
    if dep["spec"]!=spec:
        replace(call,"deployment",dep,"spec",spec,dry=True)
    for k,h in autos.items():
        policy=state["policies"][k]
        services.set_behavior(call,h,policy["frozen"],dry=True)
        services.set_behavior(call,h,policy["behavior"],metrics=policy["prior" if rollback else "combined"],dry=True)
    plan=dict(action=action,project=args.project,operation=args.operation,hosts=hosts,adapter=want,
              current=current_image(dep),rules=grants,policies=state["policies"],revision=digest([state,previous]))
    token=digest(plan)
    if approve is None:
        return dict(plan,sha256=token)
    require(secrets.compare_digest(approve,token) and journal.read()==previous,"Metering approval expired")
    state["phase"]="reverting" if rollback else "updating"
    journal.write(state)

    def guard(*,healthy=False):
        nonlocal dep,role,apps,autos
        now,dep,role,apps,autos=config(call,args,root,hosts,healthy=healthy)
        require(now==proof and revision(dep)==state["deployment"] and
                role["metadata"]["resourceVersion"]==state["roleVersion"] and
                digest(services.hpa_proof(autos))==state["autos"] and journal.read()==state,
                "Concurrent metering change. Keep the journal and reconcile before continuing")

    def set_scaling(freeze):
        for k in sorted(state["policies"]):
            guard()
            policy=state["policies"][k]
            behavior=policy["frozen" if freeze else "behavior"]
            metrics_=autos[k]["spec"]["metrics"] if freeze else policy["prior" if rollback else "combined"]
            if autos[k]["spec"]["behavior"]==behavior and autos[k]["spec"]["metrics"]==metrics_:
                continue
            autos[k]=services.set_behavior(call,autos[k],behavior,metrics=metrics_)
            state["autos"]=digest(services.hpa_proof(autos))
            journal.write(state)

    def set_rules():
        guard()
        if role["rules"]!=grants:
            result=replace(call,"role",role,"rules",grants)
            state["roleVersion"]=result["metadata"]["resourceVersion"]
            journal.write(state)

    set_scaling(True)
    if not rollback:
        set_rules()
    guard()
    if dep["spec"]!=spec:
        dep=replace(call,"deployment",dep,"spec",spec)
        state["deployment"]=revision(dep)
        journal.write(state)
    call("rollout","status","deployment/"+args.project+"-demand","--timeout=120s")
    guard(healthy=True)
    if rollback:
        set_rules()
    require_samples(call,args,apps,state["policies"],rollback=rollback)
    guard(healthy=True)
    set_scaling(False)
    guard(healthy=True)
    state["phase"]="reverted" if rollback else "complete"
    journal.write(state)
    return dict(phase=state["phase"],image=want,policies=sorted(autos))


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("--action",choices=("upgrade","finish","rollback"),required=True)
    parser.add_argument("--confirm-operation",required=True)
    parser.add_argument("--image")
    parser.add_argument("--meter-node",action="append",required=True,metavar="NAME=UID")
    parser.add_argument("--apply",metavar="PREVIEW_SHA256")
    cli=parser.parse_args()
    require(len(cli.meter_node)==2,"Review both meter nodes")
    hosts=dict(value.split("=",1) for value in cli.meter_node)
    args=argparse.Namespace(kubeconfig="/etc/rancher/k3s/k3s.yaml",**{
        key:os.environ["SBI_JOIN_"+key.upper()] for key in
        ("cluster","namespace","namespace_uid","operation","project","server")})
    require(args.operation==cli.confirm_operation and re.fullmatch("[0-9a-f]{32}",args.operation),
            "Explicit confirmation of the bound operation is required")
    call,_,_=cluster_join._cluster(args)
    path=project_starter._state(args)
    with checkpoint.runtime_reader(path), checkpoint.locked(scaling.meter_journal(args)) as journal:
        result=execute(call,args,checkpoint.snapshot(path),hosts,journal,cli.action,cli.image,cli.apply)
        print(json.dumps(result,sort_keys=True))
