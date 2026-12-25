"""Explicit, create-only V3 metering tier. Never redirect existing traffic."""
import base64
import json
from pathlib import Path
import re
import subprocess
import tempfile

import cluster_join
import compute_nodes
import capacity
import topology
from ecs import require
import metrics
import project_scaling


def certificate(service):
    with tempfile.TemporaryDirectory() as directory:
        subprocess.run(["openssl","req","-new","-x509","-newkey","rsa:3072","-nodes",
                        "-days","365","-subj","/CN="+service,"-addext","subjectAltName=DNS:"+service,
                        "-keyout","tls.key","-out","tls.crt"],cwd=directory,check=True,capture_output=True)
        return {k:base64.b64encode((Path(directory)/k).read_bytes()).decode() for k in ("tls.key","tls.crt")}


def seats(call,args,root,hosts):
    live=root["evolution"]["ha"] if root.get("evolution",{}).get("phase")=="complete" else root
    layout=live["identity"]
    registered=layout["app"]
    excluded={x["name"] for x in [layout["db"],*layout.get("replicas",[]),*layout.get("readers",[]),
                                    layout.get("witness")] if x}
    require(len(hosts)==2,"Two distinct metering hosts required")
    inventory={n["name"]:(n,obj) for n,obj in compute_nodes._inventory(call)}
    zones=set()
    for name,uid in hosts.items():
        require(name in inventory and name not in excluded,"Unknown or protected metering host")
        n,obj=inventory[name]
        labels=obj["metadata"]["labels"]
        anchor=(name,uid)==(registered["name"],registered["uid"])
        worker=(not n["control"] and labels.get(cluster_join.PROJECT)==args.operation
                and labels.get(cluster_join.ROLE,"worker")=="worker")
        require(n["uid"]==uid and n["schedulable"] and (anchor or worker),"Unverified metering node")
        zones.add(labels["kubernetes.io/hostname"])
    require(len(zones)==2,"Metering hosts share a failure domain")


def verify_routes(call,ident,labels,hosts,deployment_uid,service_uid):
    """Do not register a provider backed by a partial or foreign endpoint set."""
    import time
    deadline=time.monotonic()+20
    selector=",".join(k+"="+v for k,v in sorted(labels.items()))
    while True:
        service=json.loads(call("get","service/"+ident,"-o","json"))
        require(service["metadata"]["uid"]==service_uid and service["spec"]["selector"]==labels
                and not service["metadata"].get("deletionTimestamp"),"Metering service changed")
        sets={rs["metadata"]["uid"] for rs in topology._items(call,"replicasets","-l",selector)
              if capacity._owner(rs,"Deployment")==deployment_uid}
        ready={}
        for pod in topology._items(call,"pods","-l",selector):
            require(capacity._owner(pod,"ReplicaSet") in sets,"Unexpected metering pod")
            if topology._ready(pod) and not pod["metadata"].get("deletionTimestamp"):
                node=pod["spec"]["nodeName"]
                require(node in hosts and node not in ready,"Unexpected metering placement")
                ready[node]=(pod["metadata"]["uid"],pod["status"]["podIP"])
        endpoints={}
        for page in topology._items(call,"endpointslices","-l","kubernetes.io/service-name="+ident):
            owner,=[r for r in page["metadata"]["ownerReferences"] if r.get("controller")]
            require(owner["kind"]=="Service" and owner["uid"]==service_uid,"Metering service replaced")
            for ep in page.get("endpoints",[]):
                if not ep["conditions"].get("ready") or ep["conditions"].get("terminating"):
                    continue
                ref=ep["targetRef"]
                node=ep["nodeName"]
                require(ref["kind"]=="Pod" and node not in endpoints and node in hosts,
                        "Unexpected metering endpoint")
                address,=ep["addresses"]
                endpoints[node]=(ref["uid"],address)
                require(node not in ready or ready[node]==endpoints[node],"Metering endpoint changed")
        if len(endpoints)==2 and endpoints==ready:
            return
        require(time.monotonic()<deadline,"Two verified metering endpoints required")
        time.sleep(1)


def install(call,args,root,image,*,hosts,lab_node=None):
    """Call only from an operator-controlled session holding the runtime lease."""
    ns,name=args.namespace,args.project
    metrics._validate(ns,name)
    require(re.fullmatch(r"[a-z0-9./:-]+@sha256:[a-f0-9]{64}",image) or
            (lab_node and image=="sbi-demand:lab9-final" and ns=="lab" and lab_node.startswith("sbi-v3-")), "Pinned adapter image required")
    project_scaling.stable_writer(args,call,root)
    seats(call,args,root,hosts)
    require(not json.loads(call("get","networkpolicies","-o","json"))["items"],
            "Review isolated topology separately; never relax network policies")
    services=json.loads(call("get","apiservices","-o","json"))["items"]
    require(not any(s["spec"].get("group")=="custom.metrics.k8s.io" for s in services),
            "Existing custom metrics provider; do not replace")
    auth=json.loads(call("get","configmap/extension-apiserver-authentication","-n","kube-system","-o","json"))["data"]
    proxy,=json.loads(auth["requestheader-allowed-names"])
    require(proxy and auth["requestheader-client-ca-file"],"Missing aggregation identity")
    pins={}
    controllers=json.loads(call("get","hpa","-o","json"))["items"]
    require(not any(h["spec"]["scaleTargetRef"]["name"] in (name+"-rest",name+"-functions")
                    and (h["metadata"].get("annotations",{}).get(cluster_join.OWNER)!=args.operation
                         or h["metadata"].get("ownerReferences")) for h in controllers),
            "Another controller owns application scaling")
    require(not any(h["spec"]["scaleTargetRef"]["name"]==name+"-demand" for h in controllers),
            "Metering replica ownership conflict")
    for kind in ("pods","replicasets","deployments"):
        selector=",".join(k+"="+v for k,v in metrics._labels(name,"demand").items())
        require(not json.loads(call("get",kind,"-l",selector,"-o","json"))["items"],
                "Existing workload matches the metering selector")
    for role in metrics.PORTS:
        dep=json.loads(call("get","deployment/"+name+"-"+role,"-o","json"))
        meta=dep["metadata"]
        require(meta["annotations"][cluster_join.OWNER]==args.operation and not meta.get("deletionTimestamp")
                and dep["spec"]["selector"]=={"matchLabels":metrics._labels(name,role)}, "Deployment binding changed")
        pins[role.upper()+"_UID"]=meta["uid"]
    ident=name+"-demand"
    labels=metrics._labels(name,"demand")
    meta=dict(name=ident,namespace=ns,labels=labels,annotations={cluster_join.OWNER:args.operation})
    def item(kind,apiVersion="v1",**kw):
        return dict(kind=kind,apiVersion=apiVersion,metadata=meta,**kw)
    cert=certificate(ident+"."+ns+".svc")
    cert["proxy.crt"]=base64.b64encode(auth["requestheader-client-ca-file"].encode()).decode()
    api="rbac.authorization.k8s.io/v1"
    config=metrics._envoy(ns,name)
    # Only the loopback admin listener is needed by the sidecar.
    config["static_resources"]["listeners"]=config["static_resources"]["listeners"][1:]
    deployment=metrics._deployment(ns,name,"meter")
    spec=deployment["spec"]
    # Bind the new Deployment UID before allowing the first pod to run.
    spec.update(replicas=0,strategy=dict(type="RollingUpdate",rollingUpdate=dict(maxUnavailable=1,maxSurge=0)),
                selector=dict(matchLabels=labels))
    spec["template"]["metadata"]["labels"]=labels
    deployment["metadata"]=meta
    pod=spec["template"]["spec"]
    del pod["topologySpreadConstraints"]
    pod["affinity"]=dict(
        nodeAffinity=dict(requiredDuringSchedulingIgnoredDuringExecution=dict(
            nodeSelectorTerms=[dict(matchFields=[dict(key="metadata.name",operator="In",values=[node])]) for node in sorted(hosts)])),
        podAntiAffinity=dict(requiredDuringSchedulingIgnoredDuringExecution=[
            dict(labelSelector=dict(matchLabels=labels),topologyKey="kubernetes.io/hostname")]))
    pod["terminationGracePeriodSeconds"]=40
    pod["serviceAccountName"]=ident
    pod["volumes"][0]["configMap"]["name"]=ident
    envoy=pod["containers"][0]
    # Let EndpointSlice removal propagate and short in-flight calls finish.
    # Do not retry or replay a business request on a different replica.
    envoy["lifecycle"]={"preStop":{"sleep":{"seconds":12}}}
    envoy["ports"].pop()
    envoy["readinessProbe"]["tcpSocket"]["port"]=3000
    pod["volumes"].extend([dict(name="cert",secret=dict(secretName=ident,defaultMode=0o440)),
        dict(name="access",projected=dict(sources=[
            dict(serviceAccountToken=dict(path="token",expirationSeconds=3600)),
            dict(configMap=dict(name="kube-root-ca.crt",items=[dict(key="ca.crt",path="ca.crt")]))]))])
    pod["containers"].append(dict(name="adapter",image=image,imagePullPolicy="Never",
        securityContext=envoy["securityContext"],resources=dict(requests=dict(cpu="20m",memory="24Mi")),
        env=[dict(name=k,value=v) for k,v in dict(pins,NAMESPACE=ns,PROJECT=name,PROXY_CN=proxy).items()],
        volumeMounts=[dict(name="cert",mountPath="/cert",readOnly=True),
                      dict(name="access",mountPath="/var/run/secrets/kubernetes.io/serviceaccount",readOnly=True)]))
    adapter=pod["containers"][1]
    adapter["env"].extend([
        dict(name="POD_UID",valueFrom=dict(fieldRef=dict(fieldPath="metadata.uid"))),
        dict(name="METER_UID",valueFrom=dict(secretKeyRef=dict(name=ident,key="deployment")))])
    adapter["readinessProbe"]={"exec":{"command":["/adapter","probe"]},"periodSeconds":2,"timeoutSeconds":3,
                                "failureThreshold":1}
    resources=[metrics._service(ns,name,role+"-pods",port,role) for role,port in metrics.PORTS.items()]
    resources.extend([item("ServiceAccount",automountServiceAccountToken=False),
        item("Role",api,rules=[dict(apiGroups=[group],resources=[kind],verbs=["list"])
                               for group,kind in [("","pods"),("apps","replicasets")]]),
        item("RoleBinding",api,roleRef=dict(apiGroup="rbac.authorization.k8s.io",kind="Role",name=ident),
             subjects=[dict(kind="ServiceAccount",name=ident,namespace=ns)]),
        item("PodDisruptionBudget","policy/v1",spec=dict(minAvailable=1,selector=dict(matchLabels=labels))),
        item("ConfigMap",immutable=True,data={"envoy.yaml":json.dumps(config)}),
        item("Service",spec=dict(selector=labels,ports=[dict(name="https",port=443,targetPort=8443)]+
                                 [dict(name=k,port=v,targetPort=v) for k,v in metrics.PORTS.items()])),
        deployment,item("Secret",immutable=True,data=cert),dict(apiVersion="apiregistration.k8s.io/v1",kind="APIService",
             metadata=dict(name="v1beta1.custom.metrics.k8s.io",annotations=meta["annotations"]),
             spec=dict(group="custom.metrics.k8s.io",version="v1beta1",groupPriorityMinimum=100,versionPriority=100,
                       service=dict(namespace=ns,name=ident,port=443),caBundle=cert["tls.crt"]))])
    for obj in resources:
        require(not call("get",obj["kind"].lower()+"/"+obj["metadata"]["name"],"--ignore-not-found","-o","name").strip(),
                "Resource already exists; stop before installation")
    # Validate scheduling and disruption constraints before reserving names.
    for obj in resources:
        call("create","--dry-run=server","-f","-",body=json.dumps(obj).encode())
    for obj in resources:
        if obj["kind"]=="Service" and obj["metadata"]["name"]==ident:
            service_uid=json.loads(call("create","-f","-","-o","json",body=json.dumps(obj).encode()))["metadata"]["uid"]
            continue
        if obj["kind"]=="Deployment":
            created=json.loads(call("create","-f","-","-o","json",body=json.dumps(obj).encode()))
            uid=created["metadata"]["uid"]
            cert["deployment"]=base64.b64encode(uid.encode()).decode()
            continue
        if obj["kind"]=="APIService":
            seats(call,args,root,hosts)
            ops=[dict(op="test",path="/metadata/uid",value=uid),
                 dict(op="test",path="/metadata/generation",value=created["metadata"]["generation"]),
                 dict(op="test",path="/spec/replicas",value=0),dict(op="replace",path="/spec/replicas",value=2)]
            call("patch","deployment/"+ident,"--type=json","-p",json.dumps(ops))
            call("rollout","status","deployment/"+ident,"--timeout=90s")
            seats(call,args,root,hosts)
            live=json.loads(call("get","deployment/"+ident,"-o","json"))
            require(live["metadata"]["uid"]==uid and live["spec"]["replicas"]==live["status"]["readyReplicas"]==2,
                    "Metering deployment changed")
            verify_routes(call,ident,labels,hosts,uid,service_uid)
            project_scaling.stable_writer(args,call,root)
            for role in metrics.PORTS:
                live=json.loads(call("get","deployment/"+name+"-"+role,"-o","json"))["metadata"]
                require(live["uid"]==pins[role.upper()+"_UID"] and not live.get("deletionTimestamp")
                        and live["annotations"][cluster_join.OWNER]==args.operation,"Deployment replaced")
        call("create","-f","-",body=json.dumps(obj).encode())


if __name__=="__main__":
    import argparse
    import os
    import checkpoint
    import project_starter
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image",required=True)
    parser.add_argument("--confirm-operation",required=True)
    parser.add_argument("--meter-node",action="append",required=True,metavar="NAME=UID")
    cli=parser.parse_args()
    require(len(cli.meter_node)==2,"Review two node names and UIDs")
    hosts=dict(value.split("=",1) for value in cli.meter_node)
    args=argparse.Namespace(kubeconfig="/etc/rancher/k3s/k3s.yaml",**{
        key:os.environ["SBI_JOIN_"+key.upper()] for key in
        ("cluster","namespace","namespace_uid","operation","project","server")})
    require(args.operation==cli.confirm_operation and re.fullmatch("[0-9a-f]{32}",args.operation),
            "Explicit confirmation of the bound operation is required")
    call,_,_=cluster_join._cluster(args)
    path=project_starter._state(args)
    with checkpoint.runtime_reader(path):
        install(call,args,checkpoint.snapshot(path),cli.image,hosts=hosts)
    call("wait","--for=condition=Available","apiservice/v1beta1.custom.metrics.k8s.io","--timeout=90s")
    print("Adapter registered. Traffic routing and HPA policies are unchanged.")
