"""Dedicated three-voter ingress. No shared Manager fallback or caller-provided guard paths."""
import hashlib
import json
import os
from pathlib import Path
import re
import sys
from types import SimpleNamespace

sys.path.insert(0,str(Path(__file__).resolve().parent))
import checkpoint
import cluster_join
import project_starter
import standard_binding
import standard_entry as entry
import standard_gateway as gateway
import v3_recovery
from ssh_deploy import require


def dedicated(args):
    return (getattr(args,"starter_state",cluster_join.STARTER_STATE)!=cluster_join.STARTER_STATE
            or os.environ.get("SBI_STARTER_TRUST")=="/run/sbi-starter-trust.json")


def directory(args):
    require(dedicated(args) and re.fullmatch("[a-f0-9]{32}",args.operation))
    return getattr(args,"starter_state",cluster_join.STARTER_STATE)/("ingress-"+args.operation)


def pins(root):
    layout=root["evolution"]["ha"]["identity"]
    require(layout["starterRole"]=="mixed" and len(layout["replicas"])==1)
    return [{k:n[k] for k in ("name","uid","ip")}
            for n in (layout["db"],layout["replicas"][0],layout["witness"])]


def manifest(root,api,files,approval):
    standard_binding.validate(dict(api=api))
    require(set(approval)=={"controller","applications","routes"} and all(
            re.fullmatch("[a-f0-9]{64}",v) for v in approval.values()))
    return dict(identity=v3_recovery.bind(root),api=api,nodes=pins(root),approval=approval,
                hashes={k:hashlib.sha256(v).hexdigest() for k,v in files.items()})


def load(args,root):
    project_starter._bound(args,root)
    path=directory(args)
    require(path.resolve()==path and path.stat().st_uid==0 and not path.stat().st_mode & 0o077)
    data=cluster_join._root_json(path/"binding.json")
    cert,key=gateway.read_certificate(path)
    rules=path/"opaque.conf"
    gateway.auth.check(rules)
    files={"fullchain.pem":cert,"privkey.pem":key,"opaque.conf":rules.read_bytes()}
    require(data==manifest(root,data["api"],files,data["approval"]),"foreign or changed project ingress")
    return data["api"],(cert,key,files["opaque.conf"]),data["approval"]


def verify(args,call,root,lease):
    import installer_standard
    import project_health
    import starter_evolve
    r=root["evolution"]["ha"]
    import runtime_topology
    runtime_topology.controller_source(root,args.cluster)
    require(root.get("pairedController") and r["database"]["failover"]["armed"]
            and installer_standard.stable_snapshot(root,lease.read()))
    starter_evolve.guard(call,r["identity"],root["operation"])
    starter_evolve.live_witness(call,r["identity"])
    health=project_health.sample(args,call,root)
    proof=installer_standard.topology_pin(call,root,r,health,lease)
    v3_recovery.verify_bound_writer(call,r)
    require(installer_standard.stable_snapshot(root,lease.read()),"concurrent change")
    return proof


def worker_proof(config,controller):
    """Host-only preflight. The guard never receives access to Worker credentials."""
    from installer_host import digest,file_sha,trusted
    import worker_guard as worker
    import worker_ledger
    files=worker.Files(config["identity"]["operation"])
    fd=files.lock(False)
    try:
        pin=file_sha(trusted(files.scope,private=True))
        original=files.read_scope(pin)
        event=files.access(pin)
        files.confirmed(pin)
        files.verify_files(original)
        worker.check_gateway(event)
        active=worker_ledger.active(files,original)
        require(active["target"]["identity"]==config["identity"] and
                active["target"]["system"]==config["system"] and
                active["target"]["api"]==config["api"] and active["control"]==config["control"]
                and active["journal"]==controller and active["protocol"]==2 and event["action"]=="grant",
                "unverified Worker ingress binding")
        worker.observe(active,True)
        require(files.access(pin)==event and files.read_scope(pin)==original,"Worker changed")
        return digest([pin,event,active["head"]])
    finally:
        os.close(fd)


def rest_route(call,root,dep,svc,seats):
    """REST may have more than two replicas. Verify each ready target, not just node names."""
    import project_lifecycle
    import topology
    from installer_host import digest
    name=dep["metadata"]["name"]
    selector=svc["spec"]["selector"]
    require(selector and svc["spec"]["type"]=="ClusterIP" and not svc["spec"].get("externalIPs"))
    query=",".join(k+"="+v for k,v in sorted(selector.items()))
    revision="deployment.kubernetes.io/revision"
    owners={(name,dep["metadata"]["uid"])}
    sets={(m["name"],m["uid"]) for rs in topology._items(call,"replicasets","-l",query)
          if (m:=rs["metadata"])["namespace"]==root["namespace"] and not m.get("deletionTimestamp")
          and project_lifecycle._child(m,"Deployment",owners)
          and m["annotations"].get(revision)==dep["metadata"]["annotations"][revision]}
    require(len(sets)==1,"ambiguous REST revision")
    addresses={n["name"]:n["ip"] for n in seats}
    pods={}
    for pod in topology._items(call,"pods","-l",query):
        m=pod["metadata"]
        node=pod["spec"]["nodeName"]
        status=pod["status"]
        require(m["namespace"]==root["namespace"] and not m.get("deletionTimestamp")
                and project_lifecycle._child(m,"ReplicaSet",sets) and topology._ready(pod)
                and node in addresses and status["hostIP"]==addresses[node] and m["uid"] not in pods,
                "foreign REST pod")
        pods[m["uid"]]=(m["name"],node,status["podIP"])
    live=set()
    for item in topology._items(call,"endpointslices.discovery.k8s.io","-l","kubernetes.io/service-name="+name):
        m=item["metadata"]
        require(m["namespace"]==root["namespace"] and not m.get("deletionTimestamp")
                and project_lifecycle._child(m,"Service",{(name,svc["metadata"]["uid"])}))
        for ep in item["endpoints"]:
            ref=ep["targetRef"]
            require(ep["conditions"].get("ready") is True and not ep["conditions"].get("terminating")
                    and ref["kind"]=="Pod" and ref["namespace"]==root["namespace"]
                    and ref["uid"] not in live and len(ep["addresses"])==1
                    and pods.get(ref["uid"])==(ref["name"],ep["nodeName"],ep["addresses"][0]),
                    "unexpected REST endpoint")
            live.add(ref["uid"])
    require(live==pods.keys() and len(pods)==dep["spec"]["replicas"]
            and {v[1] for v in pods.values()}==addresses.keys(),"incomplete REST coverage")
    return digest(pods)


def applications(call,root):
    import project_balance
    import v3_dual
    r=root["evolution"]["ha"]
    seats=pins(root)[:2]
    from installer_host import digest
    import worker_change
    proof={}
    if r.get("realtimePair"):
        import realtime_pair
        realtime_pair.verify_active(call,r)
    for role in ("auth","storage","rest","functions"):
        name=root["name"]+"-"+role
        dep=gateway.owned(call,root,"deployment",name)
        require(dep["spec"]["replicas"]>=2,"both application seats required: "+role)
        svc=gateway.owned(call,root,"service",name)
        require(svc["spec"]["selector"]==dep["spec"]["selector"]["matchLabels"]
                and not svc["spec"].get("publishNotReadyAddresses")
                and not dep["metadata"].get("ownerReferences") and not dep["spec"].get("paused"))
        proof[role]=[(obj["metadata"]["uid"],obj["spec"]) for obj in (dep,svc)]
        if role in ("auth","storage"):
            require(v3_dual._inspect(call,r,role)[0]==dep)
            v3_dual.stable(dep,role)
        else:
            pod=dep["spec"]["template"]["spec"]
            require(not pod.get("nodeName") and not pod.get("nodeSelector") and
                    all(pod.get(k)==v for k,v in project_balance._layout(dep,seats).items()))
            require(json.loads(dep["metadata"]["annotations"][project_balance.MARK])==seats
                    and project_balance._healthy(dep),"application placement conflict")
        route=(rest_route(call,root,dep,svc,seats) if role=="rest" else
               worker_change.route(call,r,dep,gateway.ROUTES[role]))
        proof[role].append(route)
    keys=gateway.owned(call,root,"secret",root["name"]+"-storage-keys")
    require(keys.get("immutable") is True)
    proof["credentials"]=[keys["metadata"]["uid"],digest(keys["data"])]
    return digest(proof)


def scope(config):
    import installer_layout
    import installer_units
    import standard_manager_install as manager
    from installer_host import trusted, decode
    ident=config["identity"]
    binding=decode(trusted(manager.ROOT/"binding",private=True).read_bytes())
    layout=installer_layout.resolve(config["control"],binding,ident,config["api"])
    require(layout.root and os.geteuid()==0)
    env=installer_units.parse_env(layout.join)
    layout.verify_join(env,ident)
    args=SimpleNamespace(project=ident["name"],namespace=ident["namespace"],operation=ident["operation"],
        cluster=ident["cluster"],namespace_uid=ident["namespaceUID"],server=env["SBI_JOIN_SERVER"],
        starter_state=layout.starter,kubeconfig="/etc/rancher/k3s/k3s.yaml")
    root=checkpoint.snapshot(project_starter._state(args))
    project_starter._bound(args,root)
    require(v3_recovery.bind(root)==ident and binding["site"]==root["identity"]["origin"])
    return args,root,binding


def receiver(settings):
    import manager_watch
    host,_=manager_watch.destination(settings)
    args,root,_=scope(dict(settings,api="https://"+host))
    require(load(args,root)[0]=="https://"+host)
    return args.starter_state


def template(root,vpc,zones):
    """Render ROS only. Neither DNS changes nor cloud credentials are part of this operation."""
    require(re.fullmatch("vpc-[a-z0-9]+",vpc) and len(zones)==2
            and len({z["VSwitchId"] for z in zones})==2 and len({z["ZoneId"] for z in zones})==2
            and all(set(z)=={"ZoneId","VSwitchId"} and re.fullmatch("vsw-[a-z0-9]+",z["VSwitchId"])
                    and re.fullmatch("[a-z0-9-]+",z["ZoneId"]) for z in zones))
    a,b,w=pins(root)
    import ipaddress
    for node in (a,b,w):
        address=ipaddress.IPv4Address(node["ip"])
        require(str(address)==node["ip"] and any(address in ipaddress.ip_network(net)
                for net in ("10.0.0.0/8","172.16.0.0/12","192.168.0.0/16")))
    require(all(len({n[k] for n in (a,b,w)})==3 for k in a))
    def resource(kind,**props):
        return dict(Type="ALIYUN::NLB::"+kind,Properties=props)
    def attr(name,key):
        return {"Fn::GetAtt":[name,key]}
    name="sbi-"+root["operation"]
    health=dict(HealthCheckEnabled=True,HealthCheckType="Http",HealthCheckConnectPort=entry.HEALTH_PORT,
                HealthCheckUrl="/ready",HttpCheckMethod="GET",HealthCheckHttpCode=["http_2xx"],
                HealthyThreshold=2,UnhealthyThreshold=2,HealthCheckInterval=5,HealthCheckConnectTimeout=3)
    lb=resource("LoadBalancer",VpcId=vpc,AddressType="Internet",AddressIpVersion="Ipv4",
                ZoneMappings=zones,CrossZoneEnabled=True,LoadBalancerName=name)
    group=resource("ServerGroup",VpcId=vpc,ServerGroupType="Ip",Protocol="TCP",ServerGroupName=name,
        PreserveClientIpEnabled=False,HealthCheckConfig=health,
        Servers=[dict(ServerType="Ip",ServerId=n["ip"],ServerIp=n["ip"],Port=entry.TLS_PORT,Weight=100) for n in (a,b)])
    listener=resource("Listener",ListenerProtocol="TCP",ListenerPort=443,LoadBalancerId=attr("Ingress","LoadBalancerId"),
                      ServerGroupId=attr("Targets","ServerGroupId"),Enable=True)
    return dict(ROSTemplateFormatVersion="2015-09-01",Resources=dict(Ingress=lb,Targets=group,HTTPS=listener),
                Outputs=dict(Endpoint=dict(Value=attr("Ingress","DNSName"))))


def prepare(config,approve):
    from installer_host import digest
    args,root,binding=scope(config)
    require(set(config)=={"identity","control","api","nodes","vpc","zones","opaqueSHA256","system"}
            and config["nodes"]==pins(root))
    host=standard_binding.validate(dict(api=config["api"]))
    require(config["api"]=="https://"+host)
    with checkpoint.runtime_preview(project_starter._state(args)) as lease:
        import installer_standard
        call,nodes,_=cluster_join._cluster(args)
        installer_standard.member_check(root,root["evolution"]["ha"],config,nodes)
        proof=verify(args,call,root,lease)
        worker=worker_proof(config,proof)
        routes=gateway.upstreams(call,root)
        require(all(binding[k+"IP"]==routes[k].split(":")[0] for k in ("auth","storage")))
        cert,key=gateway.certificate(host,args.operation)
        gateway.verify_tls(host,cert,key)
        path=gateway.auth.include_path(root)
        try:
            path.lstat()
        except FileNotFoundError:
            rules=gateway.auth.rules(None)
            require(config["opaqueSHA256"]=="absent")
        else:
            gateway.auth.check(path)
            rules=path.read_bytes()
            require(config["opaqueSHA256"]==hashlib.sha256(rules).hexdigest())
        files={"fullchain.pem":cert,"privkey.pem":key,"opaque.conf":rules}
        plan=template(root,config["vpc"],config["zones"])
        app_pin=applications(call,root)
        approval=dict(controller=proof,applications=app_pin,routes=digest(routes))
        data=manifest(root,config["api"],files,approval)
        entry.deploy(call,root,image="haproxy:3.0",api_host=host,port=gateway.PORT,nlb=True,preview=True)
        gateway.deploy(call,root,api_host=host,inputs=(cert,key,rules),preview=True)
        review=digest([config,proof,data,plan,routes,app_pin,worker])
        if approve is None:
            return dict(review=review,targets=config["nodes"][:2])
        require(review==approve and proof==verify(args,call,lease.read(),lease),"changed ingress plan")
        require(app_pin==applications(call,root) and routes==gateway.upstreams(call,root)
                and worker==worker_proof(config,proof),"application or Worker binding changed")
        dest=directory(args)
        if os.path.lexists(dest):
            require(dest.resolve()==dest and dest.is_dir() and dest.stat().st_uid==0
                    and not dest.stat().st_mode & 0o077)
            require(set(os.listdir(dest)) <= {*files,"binding.json"})
            for name,value in {**files,"binding.json":json.dumps(data,sort_keys=True).encode()}.items():
                if os.path.lexists(dest/name):
                    from installer_host import trusted
                    require(trusted(dest/name,private=True).read_bytes()==value,"existing ingress differs")
        for name,value in files.items():
            standard_binding.publish(dest/name,value)
        standard_binding.publish(dest/"binding.json",json.dumps(data,sort_keys=True).encode())
        require(load(args,root)==(config["api"],(cert,key,rules),approval))
        return plan


if __name__=="__main__":
    import argparse
    from installer_host import trusted,decode
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument("config",type=Path)
    p.add_argument("--approve")
    opts=p.parse_args()
    print(json.dumps(prepare(decode(trusted(opts.config,private=True).read_bytes()),opts.approve),indent=2))
