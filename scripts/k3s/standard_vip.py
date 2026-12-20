"""Opt-in, single reserved L2 address per project. No cloud credentials or node shell."""
from datetime import datetime, timezone
import ipaddress
import json

from standard_entry import ENTRY, OWNER, binding, require, fetch, _matches

IMAGE = "docker.io/sbi/standard-vip:v1"


def layout(record, vip):
    name, ns, op = binding(record)
    name = record["name"]+"-vip"
    data = record["evolution"]["ha"]["identity"]
    require(data["starterRole"]=="mixed" and data["witness"] and len(data["replicas"])==1)
    nodes = [data["db"], data["replicas"][0], data["witness"]]
    ip = ipaddress.IPv4Address(vip)
    require(str(ip)==vip and not (ip.is_loopback or ip.is_multicast or ip.is_unspecified or
            ip.is_link_local or ip.is_reserved) and vip not in [n["ip"] for n in nodes])
    return name, ns, op, nodes


def deploy(call, record, vip, preview=False):
    name, ns, op, nodes = layout(record,vip)
    changed=False
    def ensure(kind, suffix="", version="v1", **fields):
        nonlocal changed
        objname=name+suffix
        ref=kind.lower()+"/"+objname
        meta=dict(name=objname,namespace=ns,labels={ENTRY:op},annotations={OWNER:op})
        obj=dict(apiVersion=version,kind=kind,metadata=meta,**fields)
        old=fetch(call,ref,ns,op)
        if old:
            require(_matches(old,obj))
            if kind=="Service":
                require(old["spec"]["selector"]==obj["spec"]["selector"] and
                        old["spec"].get("externalIPs",[])==obj["spec"].get("externalIPs",[]))
            if kind=="Deployment":
                spec=old["spec"]["template"]["spec"]
                require(not any(spec.get(k) for k in ("initContainers","volumes","hostPID","hostIPC")))
                c=spec["containers"][0]
                require(not any(c.get(k) for k in ("args","envFrom","lifecycle","volumeMounts"))
                        and not c["securityContext"].get("privileged"))
        else:
            changed=True
            if not preview:
                old=json.loads(call("create","-f","-","-o","json",body=json.dumps(obj).encode()))
        return old or {}

    lease=ensure("Lease",version="coordination.k8s.io/v1",spec=dict(leaseDurationSeconds=12))
    ensure("ServiceAccount")
    rbac="rbac.authorization.k8s.io/v1"
    ensure("Role",version=rbac,rules=[dict(apiGroups=["coordination.k8s.io"],resources=["leases"],
                resourceNames=[name],verbs=["get","patch"])])
    ensure("RoleBinding",version=rbac,roleRef=dict(apiGroup="rbac.authorization.k8s.io",kind="Role",name=name),
           subjects=[dict(kind="ServiceAccount",name=name,namespace=ns)])
    check=ensure("Service","-h",spec=dict(type="ClusterIP",selector={ENTRY:op},internalTrafficPolicy="Local",
                 ports=[dict(port=8404,targetPort=8404)]))
    primary=fetch(call,"service/"+binding(record)[0]+"-c",ns,op)
    require(primary or preview)
    if primary:
        require(primary["spec"]["selector"]=={ENTRY:op,ENTRY+"-slot":"c"})
    for slot,node in zip("abc",nodes):
        labels={ENTRY+"-vip":op,ENTRY+"-vip-slot":slot}
        ref="deployment/"+name+"-"+slot
        if not (primary and check and lease):
            require(preview and not fetch(call,ref,ns,op))
            continue
        values=dict(SLOT=slot,VIP=vip,NODE=node["name"],NODE_IP=node["ip"],LEASE=name,
                    LEASE_UID=lease["metadata"]["uid"],LOCAL_CHECK=check["spec"]["clusterIP"])
        env=[dict(name=k,value=v) for k,v in values.items()]
        env.append(dict(name="POD_UID",valueFrom=dict(fieldRef=dict(fieldPath="metadata.uid"))))
        container=dict(name="vip",image=IMAGE,imagePullPolicy="Never",command=["/vip"],env=env,
            resources=dict(requests=dict(cpu="10m",memory="12Mi"),limits=dict(memory="48Mi")),
            securityContext=dict(readOnlyRootFilesystem=True,allowPrivilegeEscalation=False,runAsUser=0,
            runAsNonRoot=False,capabilities=dict(drop=["ALL"],add=["NET_RAW"])))
        pod=dict(nodeName=node["name"],serviceAccountName=name,hostNetwork=True,enableServiceLinks=True,
                 containers=[container],securityContext=dict(seccompProfile=dict(type="RuntimeDefault")))
        if slot=="c":
            pod["tolerations"]=[dict(key="supabase-manager.io/starter-role",operator="Equal",
                                    value="witness",effect="NoSchedule")]
        ensure("Deployment","-"+slot,version="apps/v1",spec=dict(replicas=1,selector=dict(matchLabels=labels),
               template=dict(metadata=dict(labels=labels),spec=pod)))
    ensure("Service",spec=dict(type="ClusterIP",selector={ENTRY:op},externalIPs=[vip],
               externalTrafficPolicy="Local",ports=[dict(port=443,targetPort=8443)]))
    return dict(changed=changed,address=vip)


def status(call,record,vip):
    name,ns,op,nodes=layout(record,vip)
    result=dict(phase="absent",address=vip,holder="")
    svc=fetch(call,"service/"+name,ns,op)
    if not svc:
        return result
    require(svc["spec"]["externalIPs"]==[vip] and svc["spec"]["selector"]=={ENTRY:op})
    lease=fetch(call,"lease/"+name,ns,op)
    if not lease:
        return dict(result,phase="degraded")
    spec=lease["spec"]
    now=datetime.now(timezone.utc)
    age=(now-datetime.fromisoformat(lease["metadata"]["creationTimestamp"].replace("Z","+00:00"))).total_seconds()
    result["phase"]="starting" if age<120 else "degraded"
    for slot,node in zip("abc",nodes):
        dep=fetch(call,"deployment/"+name+"-"+slot,ns,op)
        if not dep:
            return dict(result,phase="degraded")
        require(dep["spec"]["template"]["spec"]["nodeName"]==node["name"])
        if dep["spec"].get("replicas")!=1:
            return dict(result,phase="degraded")
        if dep.get("status",{}).get("readyReplicas",0)<1:
            return result
    owner,_,uid=(spec.get("holderIdentity") or "").partition("/")
    if owner in [node["name"] for node in nodes] and uid and spec.get("renewTime"):
        renewed=datetime.fromisoformat(spec["renewTime"].replace("Z","+00:00"))
        if -2<=(now-renewed).total_seconds()<6:
            result.update(phase="ready",holder=owner)
    return result
