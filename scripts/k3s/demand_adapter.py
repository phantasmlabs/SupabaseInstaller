"""Explicit, create-only V3 metering tier. Never redirect existing traffic."""
import base64
import json
from pathlib import Path
import re
import subprocess
import tempfile

import cluster_join
from ecs import require
import metrics
import project_scaling


def certificate(service):
    with tempfile.TemporaryDirectory() as directory:
        subprocess.run(["openssl","req","-new","-x509","-newkey","rsa:3072","-nodes",
                        "-days","365","-subj","/CN="+service,"-addext","subjectAltName=DNS:"+service,
                        "-keyout","tls.key","-out","tls.crt"],cwd=directory,check=True,capture_output=True)
        return {k:base64.b64encode((Path(directory)/k).read_bytes()).decode() for k in ("tls.key","tls.crt")}


def install(call,args,root,image,*,lab_node=None):
    """Call only from an operator-controlled session holding the runtime lease."""
    ns,name=args.namespace,args.project
    metrics._validate(ns,name)
    require(re.fullmatch(r"[a-z0-9./:-]+@sha256:[a-f0-9]{64}",image) or
            (lab_node and image=="sbi-demand:lab8b" and ns=="lab" and lab_node.startswith("sbi-v3-")), "Pinned adapter image required")
    project_scaling.stable_writer(args,call,root)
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
    spec.update(replicas=1,strategy=dict(type="Recreate"),selector=dict(matchLabels=labels))
    spec["template"]["metadata"]["labels"]=labels
    deployment["metadata"]=meta
    pod=spec["template"]["spec"]
    del pod["topologySpreadConstraints"]
    if lab_node:
        pod["nodeName"]=lab_node
    pod["serviceAccountName"]=ident
    pod["volumes"][0]["configMap"]["name"]=ident
    envoy=pod["containers"][0]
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
    resources=[metrics._service(ns,name,role+"-pods",port,role) for role,port in metrics.PORTS.items()]
    resources.extend([item("ServiceAccount",automountServiceAccountToken=False),
        item("Role",api,rules=[dict(apiGroups=[group],resources=[kind],verbs=["list"])
                               for group,kind in [("","pods"),("apps","replicasets")]]),
        item("RoleBinding",api,roleRef=dict(apiGroup="rbac.authorization.k8s.io",kind="Role",name=ident),
             subjects=[dict(kind="ServiceAccount",name=ident,namespace=ns)]),
        item("Secret",immutable=True,data=cert),
        item("ConfigMap",immutable=True,data={"envoy.yaml":json.dumps(config)}),
        item("Service",spec=dict(selector=labels,ports=[dict(name="https",port=443,targetPort=8443)]+
                                 [dict(name=k,port=v,targetPort=v) for k,v in metrics.PORTS.items()])),
        deployment,dict(apiVersion="apiregistration.k8s.io/v1",kind="APIService",
             metadata=dict(name="v1beta1.custom.metrics.k8s.io",annotations=meta["annotations"]),
             spec=dict(group="custom.metrics.k8s.io",version="v1beta1",groupPriorityMinimum=100,versionPriority=100,
                       service=dict(namespace=ns,name=ident,port=443),caBundle=cert["tls.crt"]))])
    for obj in resources:
        require(not call("get",obj["kind"].lower()+"/"+obj["metadata"]["name"],"--ignore-not-found","-o","name").strip(),
                "Resource already exists; stop before installation")
    for obj in resources:
        if obj["kind"]=="APIService":
            call("rollout","status","deployment/"+ident,"--timeout=90s")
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
    cli=parser.parse_args()
    args=argparse.Namespace(kubeconfig="/etc/rancher/k3s/k3s.yaml",**{
        key:os.environ["SBI_JOIN_"+key.upper()] for key in
        ("cluster","namespace","namespace_uid","operation","project","server")})
    require(args.operation==cli.confirm_operation and re.fullmatch("[0-9a-f]{32}",args.operation),
            "Explicit confirmation of the bound operation is required")
    call,_,_=cluster_join._cluster(args)
    path=project_starter._state(args)
    with checkpoint.runtime_reader(path):
        install(call,args,checkpoint.snapshot(path),cli.image)
    call("wait","--for=condition=Available","apiservice/v1beta1.custom.metrics.k8s.io","--timeout=90s")
    print("Adapter registered. Traffic routing and HPA policies are unchanged.")
