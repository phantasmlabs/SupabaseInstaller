"""Explicitly reviewed IPv4 profiles for dedicated V3 namespaces.

No install/upgrade hook. Use only observed client and Storage endpoints. Never infer Internet access from a URL.
"""
import base64
import ipaddress
import json
import sys
from pathlib import Path
from urllib.parse import urlsplit

sys.path.insert(0,str(Path(__file__).resolve().parent))
from compute import require
import metrics
import network_review
import standard_entry as entry
import standard_gateway as gateway
import v3_evolve
import v3_recovery


def address(ip):
    value = ipaddress.IPv4Address(ip)
    require(str(value)==ip and not (value.is_loopback or value.is_multicast or
            value.is_link_local or value.is_unspecified or value.is_reserved), "invalid reviewed address")
    return dict(ipBlock=dict(cidr=ip+"/32"))


def labels(values):
    return dict(podSelector=dict(matchLabels=values))


def rule(direction, peers, *ports):
    require(peers and ports, "empty network rule")
    return {direction:peers,"ports":[dict(protocol="TCP",port=p) for p in ports]}


def profile(r, client, storage, https=None, review=None):
    """One policy per destination role. Both directions are explicit."""
    _,ns,op = entry.binding(r)
    name = r["name"]
    layout = r["identity"]
    host=network_review.reviewed(r,client,review)
    reviewed=review is not None
    review=review or {}
    nodes = [layout["db"],*layout["replicas"]]+([layout["witness"]] if layout.get("witness") else [])
    node_ips = [address(n["ip"]) for n in nodes]
    require(len({n["ip"] for n in nodes})==len(nodes) and (host or client not in [n["ip"] for n in nodes]),
            "ambiguous client or node")
    dns = dict(namespaceSelector=dict(matchLabels={"kubernetes.io/metadata.name":"kube-system"}),
               podSelector=dict(matchLabels={"k8s-app":"kube-dns"}))
    lookup = dict(to=[dns],ports=[dict(protocol=p,port=53) for p in ("UDP","TCP")])
    app = {k:labels({"sbi-v3-app":name+"-"+k}) for k in ("auth","storage","realtime")}
    app.update({k:labels(metrics._labels(name,k)) for k in ("rest","functions","db-prom")})
    front = labels({entry.ENTRY:op})
    gates = [labels({gateway.LABEL:op+"-"+slot}) for slot in "ab"]
    # Prepared receivers retain both labels across promotion and rejoin.
    # A dedicated, admission-controlled namespace is required for these keys.
    prepared = dict(podSelector=dict(matchExpressions=[
        dict(key=k,operator="Exists") for k in ("sbi-standby","sbi-writer")]))
    db = [labels({"sbi-v3-database":op}),prepared]
    incoming = lambda peers,*ports: rule("from",peers,*ports)
    outgoing = lambda peers,*ports: rule("to",peers,*ports)
    batches = {}
    def add(batch,key,peer,ingress,egress):
        spec = dict(podSelector=peer["podSelector"],policyTypes=["Ingress","Egress"])
        if ingress:
            spec["ingress"] = ingress
        if egress:
            spec["egress"] = egress
        meta = dict(namespace=ns,name=name+"-isolate-"+key,annotations={entry.OWNER:op})
        batches.setdefault(batch,[]).append(dict(apiVersion="networking.k8s.io/v1",kind="NetworkPolicy",
                                                  metadata=meta,spec=spec))
    if host:
        gates=[address(client)]
    else:
        add("entry","entry",front,[incoming([address(client)],8443),incoming([front,*node_ips],8404,8443)],
            [outgoing([front],8404,8443),outgoing(node_ips[:2],gateway.PORT),outgoing(gates,8443)])
        for slot,gate in zip("ab",gates):
            add("entry","gateway-"+slot,gate,[incoming([front,*node_ips],8443)],
                [outgoing([app[k]],p) for k,p in gateway.ROUTES.items()])
    https = https or {}
    require(set(https)<= {"auth","functions"},"unknown HTTPS consumer")
    for role,port in gateway.ROUTES.items():
        sources = gates + ([app["storage"]] if role=="rest" else [])
        # Tenant health checks run inside Storage, including on a singleton.
        # Keep the old no-review shape reproducible for already deployed rules.
        if reviewed and role=="realtime":
            sources.append(app["storage"])
        paths = [lookup]
        if role!="functions":
            paths.append(outgoing(db,5432 if role=="realtime" else 6432))
        if role=="storage":
            ip,p = storage
            pin=review.get("storage")
            ips=pin["ips"] if pin else [ip]
            require((not pin and p in (443,9000) or pin and p==pin["port"] and ip==ips[0]) and
                    not {n["ip"] for n in nodes}.intersection(ips),"unsupported Storage endpoint")
            paths.append(outgoing([app["rest"]],3000))
            if reviewed:
                paths.append(outgoing([app["realtime"]],4000))
            paths.append(outgoing([address(v) for v in ips],p))
        if https.get(role):
            require(all(ipaddress.IPv4Address(ip).is_global for ip in https[role]),"public HTTPS only")
            paths.append(outgoing([address(ip) for ip in https[role]],443))
        add("edge" if role=="functions" else "apps",role,app[role],[incoming(sources,port)],paths)
    for key,peer in zip(("primary","prepared"),db):
        add("database",key,peer,[incoming([app["rest"],app["storage"],app["auth"]],6432),
            incoming([app["realtime"],*db],5432),incoming([app["db-prom"]],9187)],
            [outgoing(db,5432),lookup])
    add("monitor","prom",app["db-prom"],[],[outgoing(db,9187),lookup])
    network_review.extend(r,review,batches,add,lookup,gates,db,app,client)
    # Only in a dedicated namespace after every admitted workload has a rule.
    add("control","default",dict(podSelector={}),[],[])
    return batches


def audit(call,r,review=None):
    import project_health
    v3_recovery.source(call,r)
    state = r["database"]["failover"]
    system = r["database"]["replication"]["identity"]["system"]
    pair=r["identity"].get("starterRole") and r["identity"].get("witness") is None
    if pair:
        require((review or {}).get("ingress")=="host" and not state.get("armed") and not state["generation"]
                and len(state["followers"])==1,"pair cannot be armed")
    else:
        require(state["armed"]["system"]==system,"unverified takeover state")
    require(project_health.writer(call,r,state,system)==state["anchor"]["name"],"unverified writer")
    v3_recovery.verify_bound_writer(call,r)
    secret = v3_evolve._get(call,r,"secret/"+r["name"]+"-s3")
    require(secret["immutable"],"mutable Storage endpoint")
    url = urlsplit(base64.b64decode(secret["data"]["GLOBAL_S3_ENDPOINT"],validate=True).decode())
    require(url.scheme=="https" and not (url.username or url.password or url.query or url.fragment)
            and url.path in ("","/") and url.port!=0,"unreviewed Storage endpoint")
    bucket=None
    if review is not None:
        deployment=v3_evolve._get(call,r,"deployment/"+r["name"]+"-storage")
        pod=deployment["spec"]["template"]["spec"]
        app,=pod["containers"]
        env={e["name"]:e for e in app["env"]}
        virtual=r["identity"]["config"].get("ossVirtualHost",False)
        require(app["name"]=="storage" and not app.get("envFrom") and len(env)==len(app["env"])
                and env["STORAGE_BACKEND"]["value"]=="s3" and type(virtual) is bool and
                env["GLOBAL_S3_FORCE_PATH_STYLE"]["value"]==("false" if virtual else "true"),
                "Storage addressing mode changed")
        for field in ("GLOBAL_S3_ENDPOINT","GLOBAL_S3_BUCKET","REGION","AWS_ACCESS_KEY_ID","AWS_SECRET_ACCESS_KEY"):
            require(env[field]["valueFrom"]==dict(secretKeyRef=dict(name=r["name"]+"-s3",key=field)),
                    "Storage credential source changed")
        hosts={url.hostname}
        if virtual:
            bucket=base64.b64decode(secret["data"]["GLOBAL_S3_BUCKET"],validate=True).decode("ascii")
            hosts.add(bucket+"."+url.hostname)
        require(not any(hosts.intersection(row["hostnames"]) for row in pod.get("hostAliases",[])),
                "Storage DNS overridden in Pod")
    return network_review.storage_endpoint(url,review,bucket=bucket)


def items(call,kind):
    result=json.loads(call("get",kind,"-o","json"))
    require(not result.get("metadata",{}).get("continue"),"partial resource inventory")
    return result["items"]


def inventory(call,r,*,entry_ready,review=None):
    """Refuse additional deployments, unmanaged pods and ambient API access."""
    prefix,op = r["name"]+"-",r["operation"]
    state = r["database"]["failover"]
    expected = {prefix+k:metrics._labels(r["name"],k) for k in ("rest","functions","db-prom")}
    expected.update({prefix+k:{"sbi-v3-app":prefix+k} for k in ("auth","storage","realtime")})
    review=review or {}
    expected.update(network_review.extras(r,review))
    for ref in (state["primary"],*state["receiverNames"]):
        expected[ref] = ({"sbi-v3-database":op} if ref==prefix+"pg" else
                         {"sbi-standby":ref,"sbi-writer":ref})
    vip = set()
    if entry_ready:
        for slot in "abc":
            expected[prefix+"entry-"+slot] = {entry.ENTRY:op,entry.SLOT:slot}
            expected[prefix+"vip-"+slot] = {entry.ENTRY+"-vip":op,entry.ENTRY+"-vip-slot":slot}
            vip.add(prefix+"vip-"+slot)
        for slot in "ab":
            expected[prefix+"gateway-"+slot] = {gateway.LABEL:op+"-"+slot}
    svc = {obj["metadata"]["name"]:obj for obj in items(call,"services")}
    for role in (*gateway.ROUTES,"db-prom"):
        ref = prefix+role
        item = svc[ref]
        require(item["metadata"]["annotations"][entry.OWNER]==op and
                not item["metadata"].get("deletionTimestamp") and item["spec"]["type"]=="ClusterIP"
                and item["spec"]["selector"]==expected[ref]
                and [p["port"] for p in item["spec"]["ports"]]==[gateway.ROUTES.get(role,9090)],
                "unverified service "+ref)
    active = {}
    def check(ref,spec):
        require(not spec.get("hostPID") and not spec.get("hostIPC") and not spec.get("ephemeralContainers") and
                all(not c.get("securityContext",{}).get("privileged")
                    for c in [*spec["containers"],*spec.get("initContainers",[])]),"unsafe workload")
        if ref in vip:
            import standard_vip
            agent, = spec["containers"]
            security = agent["securityContext"]
            require(spec.get("hostNetwork") and spec["serviceAccountName"]==prefix+"vip"
                    and not spec.get("initContainers") and agent["image"]==standard_vip.IMAGE
                    and security["capabilities"]==dict(drop=["ALL"],add=["NET_RAW"])
                    and security["allowPrivilegeEscalation"] is False and security["readOnlyRootFilesystem"],
                    "unverified VIP account")
        elif review.get("meter") and ref==prefix+"demand":
            network_review.meter_pod(r,spec)
        else:
            require(not spec.get("hostNetwork") and spec.get("automountServiceAccountToken") is False
                    and spec.get("serviceAccountName","default")=="default" and
                    not any("serviceAccountToken" in source for v in spec.get("volumes",[])
                            for source in v.get("projected",{}).get("sources",[])),"unexpected API access")
    manifests=items(call,"deployments")
    if review.get("readers"):
        network_review.check_readers(r,expected,svc,manifests)
    for obj in manifests:
        m,s = obj["metadata"],obj["spec"]
        ref = m["name"]
        require(m["annotations"][entry.OWNER]==op and not m.get("deletionTimestamp")
                and m["namespace"]==r["namespace"] and not m.get("ownerReferences"),"foreign deployment")
        if ref==prefix+"pg" and state["generation"] and not s["replicas"]:
            continue
        if review.get("readers") and ref.startswith(prefix+"ro-") and not s["replicas"]:
            # check_readers already authenticated this stopped reader.
            continue
        require(ref in expected and s["replicas"] and s["template"]["metadata"]["labels"]==expected[ref]
                and s["selector"]==dict(matchLabels=expected[ref]),"unreviewed deployment "+ref)
        check(ref,s["template"]["spec"])
        network_review.check_addon(r,review,ref,s["template"]["spec"])
        active[m["uid"]] = ref
    require(set(active.values())==set(expected),"incomplete deployment inventory")
    replicas = {}
    for rs in items(call,"replicasets"):
        m = rs["metadata"]
        parent, = m["ownerReferences"]
        if parent["uid"] in active:
            require(parent.get("controller") and parent["kind"]=="Deployment","foreign replica controller")
            replicas[m["uid"]] = active[parent["uid"]]
    seen = set()
    for pod in items(call,"pods"):
        if pod["status"]["phase"]=="Succeeded":
            continue
        m = pod["metadata"]
        parent, = m["ownerReferences"]
        ref = replicas[parent["uid"]]
        values = dict(m["labels"])
        values.pop("pod-template-hash",None)
        require(parent.get("controller") and parent["kind"]=="ReplicaSet" and
                values==expected[ref] and not m.get("deletionTimestamp"),"unreviewed pod")
        check(ref,pod["spec"])
        seen.add(ref)
    require(seen==set(expected),"missing active workload")
    roles,bindings = items(call,"roles"),items(call,"rolebindings")
    if review.get("meter"):
        roles,bindings=network_review.verify_meter(call,r,roles,bindings,active)
    if entry_ready:
        role, = roles
        binding, = bindings
        key = prefix+"vip"
        require(all(obj["metadata"]["name"]==key and obj["metadata"]["annotations"][entry.OWNER]==op
                    for obj in (role,binding)) and role["rules"]==[dict(apiGroups=["coordination.k8s.io"],
                    resources=["leases"],verbs=["get","patch"],resourceNames=[key])] and
                binding["roleRef"]==dict(apiGroup="rbac.authorization.k8s.io",kind="Role",name=key) and
                binding["subjects"]==[dict(kind="ServiceAccount",name=key,namespace=r["namespace"])],
                "VIP RBAC drift")
    else:
        require(not roles and not bindings,"unexpected namespace permissions")
    return active


def reconcile_inventory(call,r,created):
    v3_recovery.check(call,r)
    live = items(call,"networkpolicies")
    require(len(live)==len(created),"unreviewed or missing policies")
    for obj in live:
        meta = obj["metadata"]
        prior = created.get(meta["name"])
        require(prior and not meta.get("deletionTimestamp") and
                all(meta[k]==prior["metadata"][k] for k in ("uid","resourceVersion","annotations","namespace"))
                and obj["spec"]==prior["spec"],"network policy drift")


def stage(call,r,batch,created):
    reconcile_inventory(call,r,created)
    for policy in batch:
        require(policy["metadata"]["namespace"]==r["namespace"] and
                policy["metadata"]["annotations"][entry.OWNER]==r["operation"],"wrong policy owner")
        obj = json.loads(call("create","-f","-","-o","json",body=json.dumps(policy).encode()))
        require(obj["kind"]=="NetworkPolicy" and obj["spec"]==policy["spec"] and
                all(obj["metadata"].get(k)==v for k,v in policy["metadata"].items()),
                "policy mutated by admission")
        created[policy["metadata"]["name"]] = obj
    reconcile_inventory(call,r,created)


def rollback(call,r,created):
    reconcile_inventory(call,r,created)
    for name in reversed(list(created)):
        v3_recovery.check(call,r)
        meta = created[name]["metadata"]
        options = dict(apiVersion="v1",kind="DeleteOptions",
                       preconditions={k:meta[k] for k in ("uid","resourceVersion")})
        path = "/apis/networking.k8s.io/v1/namespaces/"+r["namespace"]+"/networkpolicies/"+name
        call("delete","--raw",path,"-f","-",body=json.dumps(options).encode())
        del created[name]
    reconcile_inventory(call,r,created)


def preview(call,root,client,https):
    import project_health
    require(root["evolution"]["phase"]=="complete","incomplete transition")
    r = root["evolution"]["ha"]
    require(r["installed"] and v3_recovery.bind(root)==v3_recovery.bind(r),"project binding changed")
    control = {}
    project_health.controller(call,root,r,control)
    require(control["controller"]=="recorded","controller not stable")
    storage = audit(call,r)
    reconcile_inventory(call,r,{})
    identities = inventory(call,r,entry_ready=True)
    require(entry.status(call,root)["phase"]=="ready","entry not ready")
    current = {}
    project_health.controller(call,root,r,current)
    require(current==control,"controller changed")
    reconcile_inventory(call,r,{})
    require(inventory(call,r,entry_ready=True)==identities,"workload identity changed")
    policies = profile(r,client,storage,https)
    return dict(mode="review-only",project=v3_recovery.bind(r),controller=control,
                deployments=identities,batches=policies)


def main():
    import argparse
    import checkpoint
    import release
    parser = argparse.ArgumentParser(description="Review or explicitly apply one V3 network batch",allow_abbrev=False)
    parser.add_argument("--state",type=Path,required=True)
    parser.add_argument("--authorize-cluster",required=True)
    parser.add_argument("--kubeconfig",required=True)
    parser.add_argument("--client-ip",required=True)
    parser.add_argument("--review",type=Path,help="Explicit host gateway, add-ons and reviewed outbound endpoints")
    parser.add_argument("--journal",type=Path,help="Dedicated private rollout directory")
    change=parser.add_mutually_exclusive_group()
    change.add_argument("--apply-next",metavar="SHA256")
    change.add_argument("--rollback-last",metavar="SHA256")
    for key in ("functions","auth"):
        parser.add_argument("--"+key+"-https",action="append",default=[])
    args = parser.parse_args()
    require(args.state.is_absolute(),"absolute state path required")
    root = checkpoint.snapshot(args.state)
    require(root["identity"]["cluster"]==args.authorize_cluster,"cluster mismatch")
    call = release.kubectl(args.kubeconfig,root["namespace"])
    require(not (args.apply_next or args.rollback_last) or args.journal,"journal required for network changes")
    https=dict(auth=args.auth_https,functions=args.functions_https)
    def distinct(pairs):
        require(len(pairs)==len(dict(pairs)),"duplicate review field")
        return dict(pairs)
    review=json.loads(args.review.read_text(),object_pairs_hook=distinct) if args.review else {}
    if args.journal:
        require(args.journal.is_absolute() and args.journal.resolve()!=args.state.resolve(),"separate network journal required")
        with checkpoint.runtime_reader(args.state),checkpoint.locked(args.journal) as journal:
            result=network_review.operation(call,root,args.client_ip,https,review,journal,
                    apply=args.apply_next,undo=args.rollback_last,unchanged=lambda:checkpoint.snapshot(args.state)==root)
    elif args.review:
        result=network_review.operation(call,root,args.client_ip,https,review,None)
    else:
        result=preview(call,root,args.client_ip,https)
    require(checkpoint.snapshot(args.state)==root,"concurrent state change")
    print(json.dumps(result,sort_keys=True,indent=2))


if __name__=="__main__":
    main()
