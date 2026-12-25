"""Explicit V3 traffic declarations and per-batch, reversible NetworkPolicy rollouts."""
import hashlib
import ipaddress
import json
import re
import socket
import time

from compute import require
import compute_nodes
import standard_entry as entry
import standard_redis
import v3_recovery


def reviewed(r, client, review):
    layout=r["identity"]
    review={} if review is None else review
    require(type(review) is dict and set(review)<=
            {"ingress","studio","analytics","redis","readers","meter","edge","storage","studioAPI","edgeAPI","realtimePeers"},
            "unreviewed traffic category")
    for k in ("studio","analytics","redis","readers","meter","realtimePeers"):
        require(type(review.get(k,False)) is bool,"explicit boolean required")
    require(not review.get("analytics") or review.get("studio"),"Analytics requires Studio")
    require(bool(review.get("studio"))==("studioAPI" in review),"pin the Studio API host")
    if "edgeAPI" in review:
        require(review["edgeAPI"] in {n["ip"] for n in (layout["db"],layout.get("app")) if n},
                "Edge API must be a registered gateway")
    roles=layout.get("starterRole")
    host=review.get("ingress","paired")=="host"
    require(review.get("ingress","paired") in ("host","paired"),"unknown entry type")
    if host:
        require(layout.get("witness") is None and not review.get("redis") and
                ((roles in ("mixed","standby") and len(layout["replicas"])==1) or
                 (roles is None and len(layout["replicas"])==2 and layout.get("app"))),
                "host gateway requires the registered pair or dedicated nodes")
        require(client in {n["ip"] for n in (layout["db"],layout.get("app")) if n},
                "pin the Nginx source to a registered host")
    else:
        require(roles=="mixed" and len(layout["replicas"])==1 and layout.get("witness"),
                "paired gateway requires its witness")
    require(bool(layout.get("readers"))==bool(review.get("readers")),"reader inventory mismatch")
    if review.get("realtimePeers"):
        require(host and roles=="mixed","Realtime peer ports require the reviewed mixed pair")
    if review.get("readers"):
        import v3_reads
        require(v3_reads.policy(layout.get("readPolicy")).get("eventualTables"),"no authorized eventual tables")
    edge=review.get("edge",[])
    require(isinstance(edge,list) and len(edge)<=64,"invalid Edge destination inventory")
    pairs=set()
    for item in edge:
        require(set(item)=={"ip","port"} and ipaddress.IPv4Address(item["ip"]).is_global
                and type(item["port"]) is int and 1<=item["port"]<=65535
                and item["port"] not in (22,2379,2380,5432,6432,6443,10250)
                and (item["ip"],item["port"]) not in pairs,"unsafe Edge destination")
        pairs.add((item["ip"],item["port"]))
    return host


def storage_endpoint(url, review, *, bucket=None):
    from v3_isolation import address
    configured=(review or {}).get("storage")
    port=url.port or 443
    if configured is None:
        require(bucket is None,"pin the virtual-hosted Storage destinations")
        address(url.hostname)
        require(port in (443,9000),"pin custom object storage")
        return url.hostname,port
    require(set(configured)=={"host","ips","port"} and configured["host"]==url.hostname
            and type(configured["port"]) is int and configured["port"]==port and
            (port==443 or 1024<=port<=65535 and port not in (2379,2380,5432,6432,6443,10250)),
            "Storage endpoint differs from immutable project settings")
    ips=configured["ips"]
    require(isinstance(ips,list) and 0<len(ips)<=32 and ips==sorted(set(ips)),"invalid Storage addresses")
    for ip in ips:
        address(ip)
    require(url.hostname and re.fullmatch("[a-z0-9.-]+",url.hostname),"invalid Storage hostname")
    hosts=[url.hostname]
    if bucket is not None:
        require(re.fullmatch("[a-z0-9][a-z0-9-]{1,61}[a-z0-9]",bucket)
                and len(bucket+"."+url.hostname)<=253,"unreviewed virtual bucket hostname")
        hosts.append(bucket+"."+url.hostname)
    resolved=set()
    for host in hosts:
        rows=socket.getaddrinfo(host,port,type=socket.SOCK_STREAM)
        require(rows,"Storage hostname did not resolve")
        resolved.update(item[4][0] for item in rows)
    require(resolved==set(ips),"Storage resolution changed or dual stack unsupported")
    return ips[0],port


def extras(r,review):
    expected={}
    name,op=r["name"],r["operation"]
    if review.get("analytics"):
        expected[name+"-analytics"]={"sbi-analytics":name}
    if review.get("studio"):
        expected[name+"-studio"]={"sbi-v3-studio":name}
    if review.get("redis"):
        for slot in ("a","b","sa","sb","sc"):
            expected[name+"-redis-"+slot]={standard_redis.LABEL:op,standard_redis.SLOT:slot}
    if review.get("readers"):
        expected[name+"-read"]={"sbi-v3-route":op}
        for i,_ in enumerate(r["identity"]["readers"],1):
            ref=f"{name}-ro-{i}"
            expected[ref]={"sbi-read":ref}
    if review.get("meter"):
        import metrics
        expected[name+"-demand"]=metrics._labels(name,"demand")
    return expected


def extend(r,review,batches,add,lookup,gates,db,app,client):
    from v3_isolation import address, labels, rule
    name,op=r["name"],r["operation"]
    policies={p["metadata"]["name"].removeprefix(name+"-isolate-"):p["spec"]
              for rows in batches.values() for p in rows}
    def outgoing(peers,*ports):
        return rule("to",peers,*ports)
    def incoming(peers,*ports):
        return rule("from",peers,*ports)
    for item in review.get("edge",[]):
        policies["functions"]["egress"].append(outgoing([address(item["ip"])],item["port"]))
    if "edgeAPI" in review:
        policies["functions"]["egress"].append(outgoing([address(review["edgeAPI"])],443))
    if review.get("realtimePeers"):
        peer=app["realtime"]
        policies["realtime"]["ingress"].append(incoming([peer],4369,6369,9100))
        policies["realtime"]["egress"].append(outgoing([peer],4369,6369,9100))
    if review.get("studio"):
        studio=labels({"sbi-v3-studio":name})
        analytics=labels({"sbi-analytics":name})
        egress=[lookup,outgoing(db,5432),outgoing([address(review["studioAPI"])],443)]
        if review.get("analytics"):
            egress.append(outgoing([analytics],4000))
            udp={"from":[address(review["studioAPI"])],"ports":[dict(protocol="UDP",port=9158)]}
            add("apps","analytics",analytics,[incoming([studio],4000),udp],[lookup])
        add("apps","studio",studio,[],egress)
        for k in ("primary","prepared"):
            policies[k]["ingress"].append(incoming([studio],5432))
    if review.get("redis"):
        data=[labels({standard_redis.LABEL:op,standard_redis.SLOT:i}) for i in "ab"]
        voters=[labels({standard_redis.LABEL:op,standard_redis.SLOT:"s"+i}) for i in "abc"]
        for slot,peer in zip(("a","b","sa","sb","sc"),data+voters):
            port=26379 if slot[0]=="s" else 6379
            add("apps","redis-"+slot,peer,[incoming([*gates,*data,*voters],port)],
                [outgoing(data,6379),outgoing(voters,26379)])
        for slot in "ab":
            policies["gateway-"+slot]["egress"].extend([outgoing(data,6379),outgoing(voters,26379)])
    if review.get("readers"):
        route=labels({"sbi-v3-route":op})
        refs=[f"{name}-ro-{i}" for i,_ in enumerate(r["identity"]["readers"],1)]
        peers=[labels({"sbi-read":ref}) for ref in refs]
        add("apps","read",route,[incoming(gates,3000)],[outgoing([app["rest"],*peers],3000)])
        policies["rest"]["ingress"].append(incoming([route],3000))
        for slot in "ab":
            if "gateway-"+slot in policies:
                policies["gateway-"+slot]["egress"].append(outgoing([route],3000))
        for i,peer in enumerate(peers,1):
            add("database","reader-"+str(i),peer,[incoming([route],3000)],[outgoing(db,5432),lookup])
        for k in ("primary","prepared"):
            policies[k]["ingress"].append(incoming(peers,5432))


def digest(value):
    return hashlib.sha256(json.dumps(value,sort_keys=True,separators=(",",":")).encode()).hexdigest()


def guard_bindings(call,r,review,client,storage,https):
    """Bind address exceptions to observed workloads and private project nodes."""
    from v3_isolation import items
    layout=r["identity"]
    inventory=compute_nodes._inventory(call)
    nodes={n["name"]:n for n,_ in inventory}
    networks=[ipaddress.ip_network(c) for _,obj in inventory for c in
              (obj["spec"].get("podCIDRs") or [obj["spec"]["podCIDR"]])]
    require(len(nodes)==len(inventory) and networks,"incomplete cluster address inventory")
    for n in [layout["db"],*layout["replicas"],layout.get("app"),layout.get("witness"),*layout.get("readers",[])]:
        if n:
            live=nodes[n["name"]]
            require(live["ready"] and all(live[k]==n[k] for k in ("ip","uid")),"node binding changed")
    forbidden={n["ip"] for n in nodes.values()}
    forbidden.update(s["spec"].get("clusterIP") for s in items(call,"services"))
    external=set(review.get("storage",{}).get("ips",[storage[0]]))
    external.update(d["ip"] for d in review.get("edge",[]))
    external.update(ip for ips in https.values() for ip in ips)
    for ip in external:
        require(ip not in forbidden and not any(ipaddress.ip_address(ip) in cidr for cidr in networks),
                "external address overlaps a cluster endpoint")
    if review.get("studio"):
        deploy=next(d for d in items(call,"deployments") if d["metadata"]["name"]==r["name"]+"-studio")
        aliases=deploy["spec"]["template"]["spec"]["hostAliases"]
        require(len(aliases)==1 and aliases[0]["ip"]==review["studioAPI"] and
                review["studioAPI"] in {n["ip"] for n in nodes.values()},
                "Studio gateway alias changed")
    if review.get("ingress")=="host":
        require(client in forbidden,"unregistered host gateway")
    return {k:[n["uid"],n["ip"]] for k,n in nodes.items()}


def check_readers(r,expected,services,manifests):
    import elastic_host
    import v3_reads
    import v3_route
    prefix=r["name"]+"-"
    route=prefix+"read"
    svc=services[route]
    require(svc["metadata"]["annotations"][entry.OWNER]==r["operation"]
            and not svc["metadata"].get("deletionTimestamp") and svc["spec"]["type"]=="ClusterIP"
            and svc["spec"]["selector"]==expected[route]
            and [(p["port"],p["targetPort"]) for p in svc["spec"]["ports"]]==[(3000,3000)],
            "eventual read Service changed")
    objects={o["metadata"]["name"]:o["spec"] for o in manifests}
    router=v3_route.manifest(r,services[prefix+"rest"]["spec"]["clusterIP"])
    require(elastic_host.matches(objects[route],router),"read router or eventual tables changed")
    writer=services[prefix+"pg"]["spec"]["clusterIP"]
    registered=set()
    for i,node in enumerate(r["identity"]["readers"],1):
        ref=prefix+"ro-"+str(i)
        registered.add(ref)
        actual=objects.get(ref)
        if actual is not None:
            approved=v3_reads.manifest(r,dict(name=ref,node=node),writer)
            require(actual["replicas"] in (0,1) and
                    elastic_host.matches(actual,dict(approved,replicas=actual["replicas"])),
                    "reader slot or source changed")
        if actual is None or not actual["replicas"]:
            del expected[ref]
    require(all(not k.startswith(prefix+"ro-") or k in registered for k in objects),"unknown reader slot")


def credentials(call,r):
    import v3_evolve
    result={}
    for suffix in ("pg-keys","api","s3"):
        obj=v3_evolve._get(call,r,"secret/"+r["name"]+"-"+suffix)
        m=obj["metadata"]
        require(obj["immutable"] and m["namespace"]==r["namespace"] and m["uid"] and m["resourceVersion"],
                "missing immutable credentials")
        result[suffix]=[m["uid"],m["resourceVersion"]]
    require(result["pg-keys"][0]==r["keysUID"],"database identity changed")
    return result

def check_addon(r,review,ref,spec):
    containers={c["name"]:c["image"] for c in spec["containers"]}
    prefix=r["name"]+"-"
    if ref==prefix+"studio":
        import v3_studio
        require(containers=={"studio":v3_studio.STUDIO,"meta":v3_studio.META},"Studio image drift")
    if ref==prefix+"analytics":
        import v3_analytics
        require(containers=={"analytics":"supabase/logflare:1.14.2","vector":"timberio/vector:0.28.1-alpine",
                             "logs-db":v3_analytics.PG},"Analytics image drift")
    if ref.startswith(prefix+"redis-"):
        require(containers=={"redis":standard_redis.IMAGE},"Redis image drift")
        slot=ref.split("-")[-1]
        layout=r["identity"]
        target=dict(a=layout["db"],b=layout["replicas"][0],c=layout["witness"])[slot[-1]]
        require(spec["nodeName"]==target["name"],"Redis slot moved")
    if ref.startswith(prefix+"ro-"):
        n=int(ref.split("-")[-1])
        require(spec["nodeName"]==r["identity"]["readers"][n-1]["name"] and
                {"postgres","pgbouncer","rest"}==set(containers),"reader placement changed")


def meter_pod(r,spec):
    import metrics
    key=r["name"]+"-demand"
    meter,adapter=spec["containers"]
    grants=[(v["name"],s["serviceAccountToken"]) for v in spec["volumes"]
            for s in v.get("projected",{}).get("sources",[]) if "serviceAccountToken" in s]
    require(not spec.get("hostNetwork") and not spec.get("initContainers") and spec["serviceAccountName"]==key
            and spec.get("automountServiceAccountToken") is False and meter["name"]=="meter"
            and meter["image"]==metrics.ENVOY and adapter["name"]=="adapter"
            and re.fullmatch(r"[a-z0-9./:-]+@sha256:[a-f0-9]{64}",adapter["image"])
            and grants==[("access",dict(path="token",expirationSeconds=3600))]
            and not any(m["name"] in ("cert","access") for m in meter.get("volumeMounts",[]))
            and all(m["readOnly"] for m in adapter["volumeMounts"])
            and {m["name"] for m in adapter["volumeMounts"]}=={"access","cert"},
            "meter credentials or workload changed")


def verify_meter(call,r,roles,bindings,active):
    import demand_adapter
    import metrics
    import v3_evolve
    key=r["name"]+"-demand"
    role,=[x for x in roles if x["metadata"]["name"]==key]
    binding,=[x for x in bindings if x["metadata"]["name"]==key]
    require(all(x["metadata"]["annotations"][entry.OWNER]==r["operation"] and not x["metadata"].get("deletionTimestamp")
                for x in (role,binding)) and role["rules"] in (demand_adapter.rules(r["name"]),demand_adapter.rules(r["name"],legacy=True))
            and binding["roleRef"]==dict(apiGroup="rbac.authorization.k8s.io",kind="Role",name=key)
            and binding["subjects"]==[dict(kind="ServiceAccount",name=key,namespace=r["namespace"])],"meter RBAC drift")
    deployment=v3_evolve._get(call,r,"deployment/"+key)
    uid=deployment["metadata"]["uid"]
    svc=v3_evolve._get(call,r,"service/"+key)
    api=v3_evolve._get(call,r,"apiservice/v1beta1.custom.metrics.k8s.io")
    require(active[uid]==key and deployment["spec"]["replicas"]==2 and
            api["spec"]["service"]==dict(namespace=r["namespace"],name=key,port=443)
            and api["spec"].get("caBundle") and not api["spec"].get("insecureSkipTLSVerify"),"meter API drift")
    pod=deployment["spec"]["template"]["spec"]
    terms=pod["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
    hosts={term["matchFields"][0]["values"][0] for term in terms}
    observed={n["name"]:n["uid"] for n,_ in compute_nodes._inventory(call) if n["name"] in hosts and n["ready"]}
    require(len(terms)==len(hosts)==len(observed)==2,"meter placement changed")
    from types import SimpleNamespace
    demand_adapter.seats(call,SimpleNamespace(operation=r["operation"]),r,observed)
    demand_adapter.verify_routes(call,key,metrics._labels(r["name"],"demand"),observed,uid,svc["metadata"]["uid"])
    return [x for x in roles if x!=role],[x for x in bindings if x!=binding]


def existing_policies(call,r,review):
    from v3_isolation import items,address,labels
    imported={}
    if review.get("analytics"):
        ref=r["name"]+"-analytics"
        legacy=dict(podSelector=labels({"sbi-analytics":r["name"]})["podSelector"],policyTypes=["Ingress"],ingress=[
            {"from":[labels({"sbi-v3-studio":r["name"]})],"ports":[dict(protocol="TCP",port=4000)]},
            {"from":[address(review["studioAPI"])],"ports":[dict(protocol="UDP",port=9158)]}])
        for obj in items(call,"networkpolicies"):
            m=obj["metadata"]
            if m["name"]==ref:
                require(m["annotations"][entry.OWNER]==r["operation"] and m["namespace"]==r["namespace"]
                        and m["uid"] and m["resourceVersion"] and not m.get("ownerReferences")
                        and not m.get("deletionTimestamp") and obj["spec"]==legacy,"Analytics policy changed")
                imported[ref]=obj
    return imported


def controller(call,root,r,review):
    import project_health
    if not r["identity"].get("starterRole"):
        require(not root.get("pairedController") and not r["database"]["failover"].get("failures"),
                "unexpected controller")
        return {"controller":"dedicated","generation":r["database"]["failover"]["generation"]}
    control={}
    project_health.controller(call,root,r,control)
    if r["identity"].get("witness") is None:
        require(review.get("ingress")=="host" and control=={"controller":"disabled"} and
                not root.get("pairedController"),"two nodes cannot claim quorum failover")
    else:
        require(control["controller"]=="recorded" and -5<=time.time()-control.get("heartbeat",0)<=60,
                "controller heartbeat unavailable")
        control.pop("heartbeat")
    return control


def build(call,root,client,https,review,*,prior=None):
    import v3_isolation as net
    evolution=root.get("evolution")
    if evolution:
        require(evolution["phase"]=="complete","incomplete transition")
    r=evolution["ha"] if evolution else root
    require("realtimePair" not in r,"return Realtime to a singleton before changing its network")
    require(r["installed"] and v3_recovery.bind(root)==v3_recovery.bind(r),"project binding changed")
    host=reviewed(r,client,review)
    proof=controller(call,root,r,review)
    keys=credentials(call,r)
    storage=net.audit(call,r,review)
    inventory=guard_bindings(call,r,review,client,storage,https)
    baseline=existing_policies(call,r,review)
    if prior is not None:
        require(baseline==prior["baseline"],"original policy changed")
    policies=dict(baseline)
    if prior:
        policies.update(prior["created"])
    net.reconcile_inventory(call,r,policies)
    ids=net.inventory(call,r,entry_ready=not host,review=review)
    status=entry.status(call,root)["phase"]
    require(status==("absent" if host else "ready"),"unexpected ingress topology")
    batches=net.profile(r,client,storage,https,review)
    if review.get("meter"):
        import demand_adapter
        from types import SimpleNamespace
        args=SimpleNamespace(namespace=r["namespace"],project=r["name"],operation=r["operation"],
                             cluster=r["identity"]["cluster"],namespace_uid=r["identity"]["namespaceUID"])
        additions,api_uid,endpoints_uid=demand_adapter.meter_policies(call,args,client if host else None)
        proof["meterAPI"]=[api_uid,endpoints_uid]
        merge_meter(batches,additions)
    require({k:v for k,v in proof.items() if k!="meterAPI"}==controller(call,root,r,review),"controller changed")
    net.reconcile_inventory(call,r,policies)
    require(ids==net.inventory(call,r,entry_ready=not host,review=review),"workload identity changed")
    # Pin the complete non-secret workload configuration, not volatile status.
    specs={x["metadata"]["name"]:digest([x["metadata"]["uid"],x["spec"]])
           for x in net.items(call,"deployments")}
    services={x["metadata"]["name"]:digest([x["metadata"]["uid"],x["spec"]]) for x in net.items(call,"services")}
    require(keys==credentials(call,r),"project credentials changed during review")
    return r,dict(project=v3_recovery.bind(r),controller=proof,nodes=inventory,deployments=ids,specs=specs,
                  services=services,credentials=keys,storage=list(storage),review=review,batches=batches),baseline

def merge_meter(batches,additions):
    # A standalone additive policy selects and isolates an open backend.
    # Merge its allowed paths into the original role policy atomically.
    meter,*routes=additions
    for extension in routes:
        spec=extension["spec"]
        target,=[p["spec"] for batch in batches.values() for p in batch
                 if p["spec"]["podSelector"]==spec["podSelector"]]
        for direction in ("ingress","egress"):
            if direction in spec:
                target.setdefault(direction,[]).extend(spec[direction])
    batches["meter"]=[meter]


def plan_steps(plan):
    # Keep metering paths present before isolating its backends. The namespace
    # deny policy is last to enter and first to leave.
    return [k for k in ("meter","entry","apps","edge","database","monitor","control") if k in plan["batches"]]


def operation(call,root,client,https,review,journal,*,apply=None,undo=None,unchanged=lambda:True):
    import v3_isolation as net
    previous=journal.read() if journal else None
    r,plan,baseline=build(call,root,client,https,review,prior=previous)
    sequence=plan_steps(plan)
    state=previous or dict(operation=r["operation"],identity=v3_recovery.bind(r),plan=plan,
                           baseline=baseline,created={},order=[])
    require(state["plan"]==plan and state["identity"]==v3_recovery.bind(r) and
            state["operation"]==r["operation"] and unchanged(),"project or reviewed topology changed")
    order=state["order"]
    created=state["created"]
    flat=[(k,p) for k in sequence for p in plan["batches"][k]]
    names=[item["metadata"]["name"] for _,item in flat]
    require(order==names[:len(order)] and len(names)==len(set(names)) and set(order)==set(created),
            "incomplete network history")
    for _,item in flat[:len(order)]:
        require(created[item["metadata"]["name"]]["spec"]==item["spec"],"recorded policy changed")
    def view():
        next_group=flat[len(order)][0] if len(order)<len(flat) else None
        last=flat[len(order)-1][0] if order else None
        return dict(plan=plan,installed=list(order),next=next_group,rollback=last,
                    sha256=digest(state))
    preview=view()
    if apply is None and undo is None:
        return preview
    require(journal and bool(apply)!=bool(undo) and (apply or undo)==preview["sha256"],
            "preview changed; inspect the new plan")
    def check(*,batch=False):
        require(unchanged() and controller(call,root,r,review)==
                {k:v for k,v in plan["controller"].items() if k!="meterAPI"},"controller or journal changed")
        require(credentials(call,r)==plan["credentials"],"project credentials changed")
        if batch:
            storage=net.audit(call,r,review)
            require(list(storage)==plan["storage"] and
                    guard_bindings(call,r,review,client,storage,https)==plan["nodes"] and
                    net.inventory(call,r,entry_ready=review.get("ingress")!="host",review=review)==plan["deployments"],
                    "project membership or endpoints changed")
        if review.get("meter"):
            import demand_adapter
            from types import SimpleNamespace
            args=SimpleNamespace(namespace=r["namespace"],project=r["name"],operation=r["operation"])
            rows,service,endpoints=demand_adapter.meter_policies(call,args,client if review.get("ingress")=="host" else None)
            require([service,endpoints]==plan["controller"]["meterAPI"] and rows[0]==plan["batches"]["meter"][0],
                    "meter API endpoints changed")
        net.reconcile_inventory(call,r,{**baseline,**created})
        # An operator may have redeployed a workload between two creates.
        for kind,key in (("deployments","specs"),("services","services")):
            actual={o["metadata"]["name"]:digest([o["metadata"]["uid"],o["spec"]]) for o in net.items(call,kind)}
            require(actual==plan[key],"resource identity or configuration changed")
    if apply:
        require(preview["next"],"all batches already installed")
        batch=[item for group,item in flat[len(order):] if group==preview["next"]]
        for item in batch:
            res=json.loads(call("create","--dry-run=server","-f","-","-o","json",body=json.dumps(item).encode()))
            require(res["spec"]==item["spec"] and all(res["metadata"].get(k)==v for k,v in item["metadata"].items()),
                    "policy mutated during admission")
        for index,item in enumerate(batch):
            check(batch=index==0)
            name=item["metadata"]["name"]
            # A lost response is an unknown outcome. Never claim an object
            # by name or automatically replay a write.
            obj=json.loads(call("create","-f","-","-o","json",body=json.dumps(item).encode()))
            m=obj["metadata"]
            require(obj["kind"]=="NetworkPolicy" and obj["spec"]==item["spec"] and m["uid"]
                    and m["resourceVersion"] and not m.get("ownerReferences") and not m.get("deletionTimestamp")
                    and all(m.get(k)==v for k,v in item["metadata"].items()),"policy admission changed")
            created[name]=obj
            order.append(name)
            journal.write(state)
    else:
        require(preview["rollback"],"no managed network rules to remove")
        for index,(group,item) in enumerate(reversed(flat[:len(order)])):
            if group!=preview["rollback"]:
                break
            check(batch=index==0)
            name=item["metadata"]["name"]
            m=created[name]["metadata"]
            options=dict(apiVersion="v1",kind="DeleteOptions",
                         preconditions={k:m[k] for k in ("uid","resourceVersion")})
            endpoint="/apis/networking.k8s.io/v1/namespaces/"+r["namespace"]+"/networkpolicies/"+name
            call("delete","--raw",endpoint,"-f","-",body=json.dumps(options).encode())
            del created[name]
            order.pop()
            journal.write(state)
    check(batch=True)
    return view()
