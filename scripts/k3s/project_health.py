"""Read-only cluster observations. Never elect, enroll, reconcile or change routing."""
import http.client
import json
import re
import time

import checkpoint
import cluster_join
from compute import require
import compute_nodes
import core_pg
import project_starter
import standard_entry
import starter_controller
import v3_evolve
import v3_recovery


def linearizable():
    client = http.client.HTTPConnection("127.0.0.1",2381,timeout=2)
    try:
        client.request("GET","/readyz/linearizable_read")
        response = client.getresponse()
        return response.status == 200 and response.read(16).strip() == b"ok"
    except (OSError,http.client.HTTPException):
        return None
    finally:
        client.close()


def probe(args, root, now, out=None):
    # Only consume a local, operator-provisioned monitor receipt. No URL from
    # a client or a cluster object is fetched by this privileged process.
    path = cluster_join.STARTER_STATE/("probe-"+args.operation+".json")
    if not path.exists():
        return "unknown"
    value = cluster_join._root_json(path)
    host = project_starter.entry_binding(args,root,preview=True)[0]
    require(value == dict(identity=v3_recovery.bind(root),host=host,at=value["at"],ok=value["ok"])
            and type(value["ok"]) is bool and type(value["at"]) is int and value["at"] <= now+2,
            "foreign probe")
    if out is not None:
        out["externalAt"] = value["at"]
    if now-value["at"] > 60:
        return "stale"
    return "ready" if value["ok"] else "failed"


def controller(call,root,r,out):
    layout = r["identity"]
    binding = root.get("pairedController")
    if not binding:
        out["controller"] = "disabled" if not layout.get("witness") and layout.get("starterRole") else "unknown"
        return
    require(binding == dict(starter_controller._binding(r),uid=binding["uid"]) and binding["uid"],
            "controller binding changed")
    member = starter_controller.Member(call,binding,layout["db"]["name"])
    member._load()  # no mirror, no election, no CAS
    state = member.state
    current = state["record"]
    require(checkpoint._binding(current)==checkpoint._binding(r) and current["keysUID"]==r["keysUID"]
            and current["database"]["failover"]==r["database"]["failover"], "controller journal conflict")
    if not state["holder"]:
        require(state["term"]==0 and not state["busy"], "missing controller holder")
        out["controller"] = "vacant"
        return
    holder, nonce = state["holder"].split("/")
    require(holder in (layout["db"]["name"],layout["replicas"][0]["name"])
            and re.fullmatch("[a-f0-9]{32}",nonce) and state["term"]>0, "foreign controller")
    out.update(controller="busy" if state["busy"] else "recorded",holder=holder,term=state["term"])


def writer(call,r,state,system):
    name = r["name"]+"-pg"
    route = v3_evolve._get(call,r,"service/"+name)
    dep = v3_evolve._get(call,r,"deployment/"+state["primary"])
    selector = state["selector"]
    require(selector and route["metadata"]["uid"]==state["serviceUID"] and route["spec"]["selector"]==selector
            and dep["metadata"]["uid"]==state["uid"] and dep["spec"]["replicas"]==1
            and dep["spec"]["template"]["spec"]["nodeName"]==state["anchor"]["name"],
            "writer identity conflict")
    endpoints = json.loads(call("get","endpoints/"+name,"-o","json"))
    addresses = [a for s in endpoints.get("subsets",[]) for a in s.get("addresses",[])]
    require(len(addresses)==1 and not any(s.get("notReadyAddresses") for s in endpoints["subsets"]),
            "ambiguous write route")
    target = addresses[0]["targetRef"]
    pod = json.loads(call("get","pod/"+target["name"],"-o","json"))
    m = pod["metadata"]
    require(target["kind"]=="Pod" and target["uid"]==m["uid"] and target["namespace"]==r["namespace"]
            and not m.get("deletionTimestamp") and pod["spec"]["nodeName"]==state["anchor"]["name"]
            and pod["status"]["podIP"]==addresses[0]["ip"] and all(m["labels"].get(k)==v for k,v in selector.items()),
            "foreign writer endpoint")
    owner, = m["ownerReferences"]
    require(owner["kind"]=="ReplicaSet" and owner["controller"],"unexpected writer owner")
    rs = json.loads(call("get","replicaset/"+owner["name"],"-o","json"))["metadata"]
    parent, = rs["ownerReferences"]
    require(rs["uid"]==owner["uid"] and parent["kind"]=="Deployment" and parent["controller"]
            and parent["uid"]==state["uid"] and parent["name"]==state["primary"],"writer owner changed")
    actual = core_pg.sql(call,state["primary"],"supabase_admin",
        "SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery() "
        "AND current_setting('transaction_read_only')='off' AND current_setting('fsync')='on' "
        "AND current_setting('synchronous_commit') IN ('on','remote_apply')")
    require(actual==system and actual.isdigit(),"writer system mismatch")
    return state["anchor"]["name"]


def sample(args,call,root,*,read=linearizable,out=None):
    now = int(time.time())
    if out is None:
        out = {}
    out.update(at=now,blocked="identity")
    if root["identity"].get("single"):
        project_starter._bound(args,root)
    else:
        require(root["identity"]["replicas"] and root["identity"]["db"]["ip"]==args.server
                and (root["name"],root["namespace"],root["operation"])==(args.project,args.namespace,args.operation)
                and (root["identity"]["cluster"],root["identity"]["namespaceUID"])==(args.cluster,args.namespace_uid),
                "foreign project")
    evolution = root.get("evolution",{})
    require(evolution.get("phase") in (None,"cancelled","complete"),"transition in progress")
    r = evolution["ha"] if evolution.get("phase")=="complete" else root
    require(r["installed"] and v3_recovery.bind(r)==v3_recovery.bind(root),"project changed")
    v3_recovery.check(call,r)
    layout = r["identity"]
    out["blocked"] = "quorum"
    inventory = compute_nodes._inventory(call)
    pins = [layout["db"],*layout.get("replicas",[])]
    if layout.get("witness"):
        pins.append(layout["witness"])
    voters = {n["name"]:n for n,obj in inventory if "node-role.kubernetes.io/etcd" in obj["metadata"]["labels"]}
    if layout.get("starterRole") or layout.get("single"):
        require(len(voters)==len(pins) and all(all(voters[p["name"]][k]==p[k] for k in ("ip","uid"))
                for p in pins),"unregistered voter")
    require(voters, "no registered etcd voters")
    proof = read()
    quorum = "unknown" if proof is None else "ready" if proof and call("get","--raw=/readyz/etcd").strip()==b"ok" else "failed"
    out.update(quorum=quorum,voters=len(voters),blocked="external")
    out.update(external=probe(args,root,now,out),blocked="gateway")
    out.update(gateway=standard_entry.status(call,root)["phase"],blocked="controller")
    controller(call,root,r,out)
    out["blocked"] = "writer"
    if layout.get("single"):
        state,_ = v3_evolve._guard(call,r)
        state["selector"] = {"sbi-v3-database":r["operation"]}
        out.update(writer=writer(call,r,state,state["system"]),sync=0,expected=0)
    else:
        db = r["database"]
        state = db["failover"]
        v3_recovery.registered_receivers(r)
        require(state["phase"]=="watch" and not r.get("migration"),"writer transition")
        require(layout.get("witness") or not layout.get("starterRole") or not state.get("armed"),
                "pair cannot be armed")
        out.update(writer=writer(call,r,state,db["replication"]["identity"]["system"]),
                   expected=len(state["followers"]))
        out["blocked"] = "sync"
        v3_recovery.check_streams(call,r,lambda q: core_pg.sql(call,state["primary"],"supabase_admin",q))
        out["sync"] = out["expected"]
    out.pop("blocked")
    return out


def observe(args,call):
    out = dict(at=int(time.time()),blocked="identity")
    try:
        path = project_starter._state(args)
        root = checkpoint.snapshot(path)
        sample(args,call,root,out=out)
        if checkpoint.snapshot(path)!=root:
            return dict(at=out["at"],blocked="identity")
    except (KeyError,TypeError,ValueError,RuntimeError,OSError,IndexError):
        # Stop at the first failed boundary. Never convert partial results to
        # an election decision, nor disclose SQL or a raw exception.
        out.setdefault("blocked","identity")
    return out
