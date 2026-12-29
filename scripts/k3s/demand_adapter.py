"""Explicit, create-only V3 metering tier. Never redirect existing traffic."""
import base64
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile
import sys

if __name__ == "__main__":
    sys.path.insert(0,str(Path(__file__).resolve().parent))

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


def policy_inventory(call,args):
    policies = {}
    for obj in topology._items(call,"networkpolicies"):
        m = obj["metadata"]
        require(m["namespace"]==args.namespace and m["uid"] and m["resourceVersion"]
                and not m.get("deletionTimestamp") and not m.get("ownerReferences")
                and m.get("annotations",{}).get(cluster_join.OWNER)==args.operation
                and m["name"] not in policies,"Foreign or unstable network policy")
        policies[m["name"]] = obj
    return policies


def network_plan(call,args,policies,root=None):
    """Build only additive, directional rules. Never isolate a previously open backend."""
    from v3_isolation import labels, rule, address
    from standard_gateway import LABEL
    name,ns,op = args.project,args.namespace,args.operation
    gate = [labels({LABEL:op+"-"+slot}) for slot in "ab"]
    meter = labels(metrics._labels(name,"demand"))
    backends = {k:labels(metrics._labels(name,k)) for k in metrics.PORTS}
    prefix = name+"-isolate-"
    roles = {"rest","functions"}
    full = roles | {"entry","gateway-a","gateway-b","auth","storage","realtime","primary","prepared","prom","default"}
    require(set(policies) in ({prefix+k for k in roles},{prefix+k for k in full}),
            "Expected reviewed V3 isolation profile or isolated REST/Functions pair")
    if len(policies)==2:
        for k,p in metrics.PORTS.items():
            sources = gate + ([labels({"sbi-v3-app":name+"-storage"})] if k=="rest" else [])
            require(policies[prefix+k]["spec"]==dict(podSelector=backends[k]["podSelector"],
                    policyTypes=["Ingress"],ingress=[rule("from",sources,p)]),"Unreviewed backend isolation")
    else:
        # Rebuild the entire V3 profile, including the reviewed external
        # destinations. A matching name alone cannot authorize a new path.
        import v3_isolation
        r = root["evolution"]["ha"]
        def host(peer):
            return peer["ipBlock"]["cidr"].removesuffix("/32")
        client = host(policies[prefix+"entry"]["spec"]["ingress"][0]["from"][0])
        storage = policies[prefix+"storage"]["spec"]["egress"][-1]
        endpoint = host(storage["to"][0]),storage["ports"][0]["port"]
        https = {k:[host(peer) for route in policies[prefix+k]["spec"]["egress"]
                    for peer in route["to"] if "ipBlock" in peer] for k in ("auth","functions")}
        def approved(review):
            profile = v3_isolation.profile(r,client,endpoint,https,review)
            return {item["metadata"]["name"]:item["spec"] for batch in profile.values() for item in batch}
        require({k:v["spec"] for k,v in policies.items()} in (approved(None),approved({})),
                "V3 isolation profile changed")

    additions,api_uid,endpoints_uid=meter_policies(call,args,paired=len(policies)>2)
    scope = dict(cluster=args.cluster,namespaceUID=args.namespace_uid,operation=op,existing=policies,
                 apiUID=api_uid,endpointsUID=endpoints_uid,additions=additions)
    return scope,hashlib.sha256(json.dumps(scope,sort_keys=True).encode()).hexdigest()


def meter_policies(call,args,host=None,*,paired=True):
    from v3_isolation import labels, rule, address
    from standard_gateway import LABEL
    name,ns,op=args.project,args.namespace,args.operation
    gate=[address(host)] if host else [labels({LABEL:op+"-"+slot}) for slot in "ab"]
    meter=labels(metrics._labels(name,"demand"))
    backends={k:labels(metrics._labels(name,k)) for k in metrics.PORTS}
    # Use the real Service address and its post-DNAT API destinations.
    svc = json.loads(call("get","service/kubernetes","-n","default","-o","json"))
    api = json.loads(call("get","endpoints/kubernetes","-n","default","-o","json"))
    nodes = {n["ip"] for n,_ in compute_nodes._inventory(call) if n["control"] and n["ready"] and n["ip"]}
    ips = set()
    for group in api["subsets"]:
        require(not group.get("notReadyAddresses") and len(group["ports"])==1
                and group["ports"][0]["port"]==6443 and group["ports"][0]["protocol"]=="TCP",
                "Unsupported API endpoint")
        ips.update(a["ip"] for a in group["addresses"])
    require(ips and ips <= nodes and any(p["port"]==443 and p["targetPort"]==6443 for p in svc["spec"]["ports"]),
            "Unbound API endpoints")
    servers = [address(ip) for ip in sorted(ips)]
    dns = dict(namespaceSelector=dict(matchLabels={"kubernetes.io/metadata.name":"kube-system"}),
               podSelector=dict(matchLabels={"k8s-app":"kube-dns"}))
    ingress = [rule("from",gate,3000,9000),rule("from",[meter],9443),rule("from",servers,8443)]
    egress = [rule("to",[meter],9443),rule("to",servers,6443),
              rule("to",[address(svc["spec"]["clusterIP"])],443),
              dict(to=[dns],ports=[dict(protocol=p,port=53) for p in ("UDP","TCP")])]
    egress += [rule("to",[backends[k]],p) for k,p in metrics.PORTS.items()]
    def policy(key,peer,**rules):
        return dict(apiVersion="networking.k8s.io/v1",kind="NetworkPolicy",
                    metadata=dict(name=name+"-demand-"+key,namespace=ns,annotations={cluster_join.OWNER:op}),
                    spec=dict(podSelector=peer["podSelector"],policyTypes=[k.title() for k in rules],**rules))
    additions = [policy("meter",meter,ingress=ingress,egress=egress)]
    additions += [policy(k,backends[k],ingress=[rule("from",[meter],p)]) for k,p in metrics.PORTS.items()]
    if not host and paired:
        additions += [policy("gateway-"+slot,peer,egress=[rule("to",[meter],3000,9000)])
                      for slot,peer in zip("ab",gate)]
    return additions,svc["metadata"]["uid"],api["metadata"]["uid"]


def config_for(ns,name):
    config=metrics._envoy(ns,name)
    # Only the loopback admin listener is needed by the sidecar.
    config["static_resources"]["listeners"]=config["static_resources"]["listeners"][1:]
    # Fixed numeric fields only. No headers, query strings, paths or request bodies.
    rest, = [x for x in config["static_resources"]["listeners"] if x["name"]=="rest"]
    manager=rest["filter_chains"][0]["filters"][0]["typed_config"]
    manager["access_log"]=[{"name":"envoy.access_loggers.stdout","typed_config":{
        "@type":"type.googleapis.com/envoy.extensions.access_loggers.stream.v3.StdoutAccessLog",
        "log_format":{"text_format_source":{"inline_string":"SBI_REST %UPSTREAM_HOST% %DURATION% %RESPONSE_CODE%\n"}}}}]
    return config


def rules(name,legacy=False):
    rules=[dict(apiGroups=[group],resources=[kind],verbs=["list"])
           for group,kind in [("","pods"),("apps","replicasets")]]
    if not legacy:
        rules.extend([dict(apiGroups=["metrics.k8s.io"],resources=["pods"],verbs=["list"]),
                      dict(apiGroups=["apps"],resources=["deployments"],verbs=["get"],
                           resourceNames=[name+"-rest",name+"-functions"])])
    return rules


def install(call,args,root,image,*,hosts,lab_node=None,network_digest=None):
    """Call only from an operator-controlled session holding the runtime lease."""
    ns,name=args.namespace,args.project
    metrics._validate(ns,name)
    require(re.fullmatch(r"[a-z0-9./:-]+@sha256:[a-f0-9]{64}",image) or
            (lab_node and image=="sbi-demand:pressure-v1" and ns=="lab" and lab_node.startswith("sbi-v3-")), "Pinned adapter image required")
    project_scaling.stable_writer(args,call,root)
    seats(call,args,root,hosts)
    existing = policy_inventory(call,args)
    expected = dict(existing)
    additions = []
    if existing:
        scope,review = network_plan(call,args,existing,root)
        require(network_digest==review,"Review network rules and confirm the exact digest")
        additions = scope["additions"]
    else:
        require(network_digest is None,"Reviewed network policies missing")

    def verify_network():
        require(policy_inventory(call,args)==expected,"Network policy changed during installation")
        if existing:
            require(network_plan(call,args,existing,root)[1]==network_digest,"API or network binding changed")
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
    config=config_for(ns,name)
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
        item("Role",api,rules=rules(name)),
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
    resources = additions + resources
    for obj in resources:
        require(not call("get",obj["kind"].lower()+"/"+obj["metadata"]["name"],"--ignore-not-found","-o","name").strip(),
                "Resource already exists; stop before installation")
    # Validate scheduling and disruption constraints before reserving names.
    for obj in resources:
        call("create","--dry-run=server","-f","-",body=json.dumps(obj).encode())
    verify_network()
    for obj in resources:
        if obj["kind"]=="NetworkPolicy":
            verify_network()
            live=json.loads(call("create","-f","-","-o","json",body=json.dumps(obj).encode()))
            require(live["spec"]==obj["spec"] and all(live["metadata"].get(k)==v for k,v in obj["metadata"].items()),
                    "Network policy mutated by admission")
            expected[obj["metadata"]["name"]]=live
            verify_network()
            continue
        if obj["kind"]=="Service" and obj["metadata"]["name"]==ident:
            service_uid=json.loads(call("create","-f","-","-o","json",body=json.dumps(obj).encode()))["metadata"]["uid"]
            continue
        if obj["kind"]=="Deployment":
            verify_network()
            created=json.loads(call("create","-f","-","-o","json",body=json.dumps(obj).encode()))
            uid=created["metadata"]["uid"]
            cert["deployment"]=base64.b64encode(uid.encode()).decode()
            continue
        if obj["kind"]=="APIService":
            verify_network()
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
            verify_network()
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
    group=parser.add_mutually_exclusive_group()
    group.add_argument("--review-network",action="store_true")
    group.add_argument("--network-sha256")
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
        root=checkpoint.snapshot(path)
        if cli.review_network:
            project_scaling.stable_writer(args,call,root)
            seats(call,args,root,hosts)
            plan,checksum=network_plan(call,args,policy_inventory(call,args),root)
            print(json.dumps(dict(plan=plan,sha256=checksum),sort_keys=True))
            raise SystemExit(0)
        install(call,args,root,cli.image,hosts=hosts,network_digest=cli.network_sha256)
    call("wait","--for=condition=Available","apiservice/v1beta1.custom.metrics.k8s.io","--timeout=90s")
    print("Adapter registered. Traffic routing and HPA policies are unchanged.")
