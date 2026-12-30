"""Project-bound starter operations, executed only in the privileged node guard."""
import os
import time
import subprocess

import aliyun_host
import checkpoint
import cluster_join
from ssh_deploy import require


def _unit(args):
    return "sbi-starter-ha@" + args.project + ".service"


def _state(args):
    return aliyun_host.STATES / args.project


def _bound(args, record):
    require(record and record.get("installed") and record["identity"].get("single")
            and record["identity"]["cluster"] == args.cluster
            and record["identity"]["namespaceUID"] == args.namespace_uid
            and record["identity"]["db"]["ip"] == args.server
            and record["operation"] == args.operation and record["name"] == args.project
            and record["namespace"] == args.namespace, "Different project journal")


def _members(nodes):
    def find(roles):
        found = [n for n in nodes if n.get("role") in roles]
        require(len(found) <= 1, "Ambiguous HA membership")
        return found[0] if found else None
    return find(("witness",)), find(("standby","mixed"))


def status(args, call, nodes):
    anchor, = [n for n in nodes if n["ip"] == args.server]
    witness, peer = _members(nodes)
    out = dict(phase="single", primary=anchor["name"], available=False, synchronous=False, automatic=False)
    if witness:
        out.update(witness=witness["name"], phase="awaiting-standby" if witness["ready"] else "degraded")
    if peer:
        out.update(standby=peer["name"], phase="degraded")
    config = cluster_join.starter_config(args)
    hosts = config.get("hosts", [])
    dynamic = bool(config.get("autoCIDRs"))
    if not dynamic and not hosts and not peer:
        return dict(out, message="HA server trust is not configured. Authorize the witness and data host before joining.")
    r = checkpoint.snapshot(_state(args))
    _bound(args,r)
    if not peer or not witness:
        if not (os.access(_state(args),os.W_OK) and os.access(cluster_join.STARTER_STATE,os.W_OK)
                and subprocess.run(["systemctl","cat",_unit(args)],stdout=subprocess.DEVNULL,timeout=5).returncode==0):
            return dict(out, message="The project HA controller or its state directory is unavailable.")
        if not (cluster_join.SERVER_TOKEN.parent/"db/etcd/member/snap/db").is_file():
            return dict(out, message="The existing K3s server must use embedded etcd.")
    if not witness and (not peer or peer["role"] == "mixed"):
        out["entry"] = preflight(args, r)
    if not peer:
        out["witnessFirst"] = not dynamic and len(hosts)==2
        out["available"] = (dynamic or out["witnessFirst"]) and out["phase"] != "degraded" and anchor["ready"]
        if not out["available"]:
            out["message"]="Check HA authorization and control plane readiness."
        return out
    e = r.get("evolution",{})
    if e.get("phase") != "complete":
        out["phase"] = "synchronizing" if e and e["phase"]!="cancelled" else "degraded"
        return out
    ha = e["ha"]
    f = ha["database"]["failover"]
    primary = f["anchor"]["name"]
    require(primary in (peer["name"],anchor["name"]))
    out.update(primary=primary, standby=peer["name"] if primary==anchor["name"] else anchor["name"])
    if (witness and not witness["ready"]) or not anchor["ready"] or not peer["ready"] or f["phase"]!="watch":
        return out
    import core_pg
    import starter_evolve
    starter_evolve.guard(call,ha["identity"],args.operation,allow_pair=not witness)
    out["synchronous"] = core_pg.sql(call,f["primary"],"supabase_admin",
        """SELECT count(*) FROM pg_stat_replication JOIN pg_stat_ssl USING(pid)
        WHERE state='streaming' AND sync_state IN ('sync','quorum') AND ssl
        AND current_setting('synchronous_commit') IN ('on','remote_apply')
        AND current_setting('synchronous_standby_names') <> ''""") == "1"
    if not witness:
        require(ha["identity"]["witness"] is None and not f.get("armed"))
        eligible = (dynamic or len(hosts)==2) and any(
            h["host"]==peer["ip"] and h["role"]==peer["role"] for h in hosts)
        out.update(phase="awaiting-witness" if out["synchronous"] else "synchronizing",
                   available=bool(eligible and out["synchronous"] and not ha.get("realtimePair")))
        return out
    try:
        starter_evolve.live_witness(call,ha["identity"])
    except (ValueError, RuntimeError, OSError, KeyError):
        out["message"] = "Witness heartbeat not verified. Check the third node."
        return out
    out["automatic"] = bool(out["synchronous"] and f.get("armed") and subprocess.run(
        ["systemctl","is-active","--quiet",_unit(args)],timeout=5).returncode==0)
    if out["automatic"]:
        out["phase"]="protected"
        out["entry"] = entry_status(args,call,r)
    return out


def start(args,call,nodes,req):
    require(set(req)=={"action","uid"} and req["action"]=="starterStart")
    witness, peer = _members(nodes)
    members = [n for n in (witness,peer) if n]
    require(peer and any(n["uid"]==req["uid"] for n in members))
    config = cluster_join.starter_config(args)
    registration = config.get("registration")
    hosts = config.get("hosts",[])
    require({(n["ip"],n["role"]) for n in members} <= {(h["host"],h["role"]) for h in hosts})
    import starter_evolve
    with checkpoint.locked(_state(args),reader_journal=True) as journal:
        _bound(args,journal.read())
        options = {}
        if registration:
            import installer_trust
            def register(record,target):
                installer_trust.before_start(args,call,registration,record,peer,witness,req["uid"])
                require(target["witness"]=={k:witness[k] for k in ("name","ip","uid")})
                record["pairedController"]=registration["controller"]
            options["registration"]=register
        params = (call,journal,peer["name"],witness["name"] if witness else None,peer["role"])
        preview = starter_evolve.start(*params,preview=True,**options)
        # Only a new mixed transition freezes writes. Resume and witness
        # binding must still work with an existing database journal.
        if peer["role"] == "mixed" and preview.get("freeze"):
            import project_balance
            target = preview["target"]
            project_balance.verify_mixed(args,target["db"],target["replicas"][0])
        require(starter_evolve.start(*params,**options)["stage"]=="complete")
        if not registration and witness and peer["role"]=="mixed":
            path=cluster_join.STARTER_STATE/("controller-"+args.operation+".json")
            if path.exists():
                binding=cluster_join._root_json(path)
                record=journal.read()
                require(binding==dict(cluster=args.cluster,name=args.project,namespace=args.namespace,
                                      operation=args.operation,uid=binding["uid"]) and binding["uid"])
                require(record.get("pairedController",binding)==binding)
                record["pairedController"]=binding
                journal.write(record)
    def capacity():
        # A legacy pair already owns its placement policy. Do not enable a
        # shared capacity unit that could be bound to another project.
        if peer["role"]=="mixed" and not registration:
            subprocess.run(["systemctl","enable","--now","sbi-mixed-capacity@"+args.project+".service"],
                           check=True, timeout=60, stdout=subprocess.DEVNULL)

    if not witness:
        for attempt in range(30):
            if status(args,call,nodes)["synchronous"]:
                capacity()
                return True
            time.sleep(2)
        raise ValueError("No verified synchronous replica")
    subprocess.run(["systemctl", "enable", "--now", _unit(args)], check=True,
                   timeout=60, stdout=subprocess.DEVNULL)
    for attempt in range(45):
        if status(args,call,nodes)["automatic"]:
            capacity()
            return True
        time.sleep(2)
    raise ValueError("No verified synchronous controller sample")


def preflight(args, record):
    try:
        import standard_gateway
        host = entry_binding(args, record, preview=True)[0]
        standard_gateway.verify_tls(host, *standard_gateway.certificate(host, args.operation))
        return dict(phase="available", managed=True)
    except (ValueError, RuntimeError, KeyError, TypeError, OSError, subprocess.SubprocessError):
        return dict(phase="blocked", message="Check the project HTTPS binding and TLS certificate.")


def entry_binding(args, record, *, preview=False):
    import json
    from urllib.parse import urlsplit
    import v3_auth_gateway
    _bound(args, record)
    if not preview:
        require(record["evolution"]["ha"]["identity"].get("starterRole") == "mixed")
    import public_entry
    if public_entry.dedicated(args):
        api,_,_=public_entry.load(args,record)
        return urlsplit(api).hostname,None,None,False
    import standard_binding
    source = standard_binding.path(args.operation)
    try:
        data = source.read_bytes()
    except FileNotFoundError:
        data = v3_auth_gateway.BINDING.read_bytes()
    binding = json.loads(data)
    require((binding["name"], binding["namespace"], binding["operation"]) ==
            (args.project, args.namespace, args.operation))
    url = urlsplit(binding["api"])
    require(url.scheme == "https" and url.hostname and not url.username and url.port in (443,None))
    table=binding.get("cachePublicTable")
    if table is not None:
        import standard_cache
        standard_cache.validate(table)
    havip = binding.get("entryHaVip")
    vip = binding.get("entryVIP")
    require(havip is None or (isinstance(havip,str) and havip and vip is None))
    return url.hostname, havip or vip, table, havip is not None


def entry_driver(call, record, havip):
    import standard_havip_service
    if havip:
        return standard_havip_service
    import standard_vip
    standard_havip_service.exclusive(call,record,False)
    return standard_vip


def entry_status(args, call, record):
    try:
        _, vip, table, havip = entry_binding(args, record)
        import standard_entry
        state = standard_entry.status(call, record)
        phase = {"absent":"available","starting":"deploying","ready":"ready",
                 "degraded":"degraded"}[state["phase"]]
        info = dict(phase=phase,managed=standard_entry.managed(call,record))
        if table:
            info["cacheTable"]=table
        if vip is not None:
            info["vipMode"] = "aliyun-havip" if havip else "l2"
            public = entry_driver(call,record,havip).status(call,record,vip)
            info.update(vip=public["address"], holder=public.get("holder",""))
            if phase=="ready" and public["phase"]!="ready":
                info.update(phase="deploying" if public["phase"]=="starting" else "degraded",
                            message="Check the reserved address and VIP announcers.")
        if phase == "ready":
            info["address"] = state["address"]
        elif phase == "degraded":
            info["message"] = "Check both HTTPS gateways, HAProxy pods and private routing."
        return info
    except (OSError, ValueError, KeyError, TypeError, RuntimeError, subprocess.SubprocessError):
        return dict(phase="blocked",message="Check the mixed node, project HTTPS binding and ingress ownership.")


def entry_deploy(args, call, nodes, req):
    import standard_entry
    witness, peer = _members(nodes)
    require(witness and peer and peer["role"]=="mixed" and witness["ready"] and peer["ready"]
            and req==dict(action="entryDeploy",uid=witness["uid"]))
    live = status(args,call,nodes)
    require(live["phase"]=="protected" and live["automatic"] and live["synchronous"]
            and live["entry"]["phase"] in ("available","degraded","ready"))
    record = checkpoint.snapshot(_state(args))
    host, vip, table, havip = entry_binding(args,record)
    layout = record["evolution"]["ha"]["identity"]
    import starter_evolve
    starter_evolve.guard(call,layout,args.operation)
    starter_evolve.live_witness(call,layout)
    require(layout["witness"]["uid"]==witness["uid"] and layout["replicas"][0]["uid"]==peer["uid"])
    managed = standard_entry.managed(call,record)
    import public_entry
    dedicated=public_entry.dedicated(args)
    options = dict(image="haproxy:3.0",api_host=host,port=18443 if managed else 443)
    extra={}
    if dedicated:
        require(managed and not table and not vip)
        options["nlb"]=True
        import standard_gateway
        from installer_host import digest
        api,extra["inputs"],approval=public_entry.load(args,record)
        require(api=="https://"+host)
        with checkpoint.runtime_preview(_state(args)) as lease:
            proof=public_entry.verify(args,call,record,lease)
        app_pin=public_entry.applications(call,record)
        require(approval==dict(controller=proof,applications=app_pin,
                routes=digest(standard_gateway.upstreams(call,record))),"reviewed entry inputs changed")
    standard_entry.deploy(call,record,preview=True,**options)
    if vip is not None:
        driver = entry_driver(call,record,havip)
        driver.deploy(call,record,vip,preview=True)
    if table:
        import standard_redis, standard_cache
        require(managed,"Caching requires managed HTTPS")
        standard_redis.deploy(call,record,preview=True)
        standard_cache.install(call,record,table)
        extra["cache"]=dict(table=table,redis=standard_redis.deploy(call,record))
    if managed:
        import standard_gateway
        standard_gateway.deploy(call,record,api_host=host,**extra)
    if dedicated:
        with checkpoint.runtime_preview(_state(args)) as lease:
            current=lease.read()
            require(public_entry.verify(args,call,current,lease)==proof and
                    public_entry.load(args,current)==(api,extra["inputs"],approval),"entry identity changed")
        require(public_entry.applications(call,current)==app_pin
                and digest(standard_gateway.upstreams(call,current))==approval["routes"],"application binding changed")
    standard_entry.deploy(call,record,**options)
    if vip is not None:
        driver.deploy(call,record,vip)
    return True
