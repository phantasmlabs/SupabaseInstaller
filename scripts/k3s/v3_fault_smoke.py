"""Opt-in disposable K3s failure drill. No host kubeconfig or existing cluster input."""
from datetime import datetime, timezone
import argparse
import json
from functools import partial
import os
import re
import time

from compute import pin, require
import compute_nodes
import core_pg
import db_promote
import p8_control as lab
import topology
import project_balance
import project_health
import starter_evolve
import starter_manager_smoke
import v3_evolve
import v3_recovery
import v3_smoke


def scale(call, record, name, uid, before, after):
    obj = v3_evolve._get(call,record,"deployment/"+name)
    m = obj["metadata"]
    require(m["namespace"] == record["namespace"] and m["uid"] == uid and obj["spec"]["replicas"] == before,
            "deployment changed before fault injection")
    patch = [dict(op="test",path="/metadata/uid",value=uid),
             dict(op="test",path="/metadata/resourceVersion",value=m["resourceVersion"]),
             dict(op="test",path="/spec/replicas",value=before),
             dict(op="replace",path="/spec/replicas",value=after)]
    call("patch","deployment/"+name,"--type=json","-p",json.dumps(patch))


def verify_database(call,r,count):
    live = v3_recovery.source(call,r)
    state = live["database"]["failover"]
    system = live["database"]["replication"]["identity"]["system"]
    name = project_health.writer(call,live,state,system)
    require(name==state["anchor"]["name"] and state["armed"]["system"]==system, "unexpected primary")
    for deployment, recovery in [(state["primary"],"f"),(state["receiverNames"][0],"t")]:
        row = core_pg.sql(call,deployment,"supabase_admin",
            "SELECT pg_is_in_recovery(),array_agg(id ORDER BY id)=ARRAY(SELECT generate_series(1,"
            +str(count)+")) FROM starter_orders")
        require(row==recovery+"|t","wrong role or transaction history")
    return name


class Faults:
    def __init__(self):
        self.start = time.monotonic()
        self.last = None

    def event(self, stage, **evidence):
        print(json.dumps(dict(stage=stage,at=datetime.now(timezone.utc).isoformat(),
                              seconds=round(time.monotonic()-self.start,2),**evidence)),flush=True)

    def pod(self,call,args,record):
        v3_recovery.check(call,record)
        dep = v3_evolve._get(call,record,"deployment/shop-rest")
        selector = ",".join(k+"="+v for k,v in dep["spec"]["selector"]["matchLabels"].items())
        def inventory():
            pods = json.loads(call("get","pods","-l",selector,"-o","json"))["items"]
            return [p for p in pods if not p["metadata"].get("deletionTimestamp")]
        def owner(pod):
            rs, = pod["metadata"]["ownerReferences"]
            require(rs["controller"] and rs["kind"]=="ReplicaSet","unexpected Pod controller")
            meta = json.loads(call("get","replicaset/"+rs["name"],"-o","json"))["metadata"]
            parent, = meta["ownerReferences"]
            require(meta["uid"]==rs["uid"] and parent["uid"]==dep["metadata"]["uid"]
                    and parent["controller"] and parent["kind"]=="Deployment","foreign REST Pod")
        nodes = {args.database_node,args.replica_node[0]}
        pods = inventory()
        require(len(pods)==2 and {p["spec"]["nodeName"] for p in pods}==nodes,"REST placement")
        for p in pods:
            owner(p)
        victim, = [p for p in pods if p["spec"]["nodeName"]==args.database_node]
        survivor, = [p for p in pods if p is not victim]
        meta = victim["metadata"]
        options = dict(apiVersion="v1",kind="DeleteOptions",preconditions=dict(uid=meta["uid"]))
        call("delete","--raw","/api/v1/namespaces/lab/pods/"+meta["name"],"-f","-",body=json.dumps(options).encode())
        url = "http://"+survivor["status"]["podIP"]+":3000/starter_orders?order=id.desc&limit=1"
        require(json.loads(lab.docker("exec",args.database_node,"wget","-T","5","-qO-",url))==[{"id":100}],
                "survivor lost data")
        self.event("rest-survived",removedUID=meta["uid"],servingUID=survivor["metadata"]["uid"])
        def restored():
            current = inventory()
            if len(current)!=2 or not all(topology._ready(p) for p in current):
                return False
            for p in current:
                owner(p)
            ids = {p["metadata"]["uid"] for p in current}
            require(survivor["metadata"]["uid"] in ids and meta["uid"] not in ids
                    and {p["spec"]["nodeName"] for p in current}==nodes,"wrong REST replacement")
            return project_balance._endpoints(call,"shop-rest",[dict(name=n) for n in nodes])
        lab.wait(restored,90)
        self.event("rest-restored")

    def pair(self,call,r):
        state = r["database"]["failover"]
        require(not state.get("armed") and not r["identity"]["witness"], "pair armed")
        v3_recovery.source(call,r)
        self.event("two-voters-no-election",generation=state["generation"])

    def voters_ready(self,call,record):
        layout = record["identity"]
        members = [layout["db"],*layout["replicas"],layout["witness"]]
        nodes = {n["name"]:(n,obj) for n,obj in compute_nodes._inventory(call)
                 if starter_evolve.ETCD in obj["metadata"]["labels"]}
        require(set(nodes)=={m["name"] for m in members},"voter membership changed")
        for member,role in zip(members,[None,"mixed","witness"]):
            node,obj = nodes[member["name"]]
            meta = obj["metadata"]
            require(pin(node)==pin(member) and not node["cordoned"] and not meta.get("deletionTimestamp"),
                    "voter identity changed")
            if role:
                require(meta["labels"].get(starter_evolve.ROLE)==role and
                        meta["labels"].get("supabase-manager.io/project")==record["operation"],"foreign voter")
        return all(node["ready"] for node,_ in nodes.values())

    def transition(self,state):
        if self.last!=state["phase"]:
            self.last=state["phase"]
            if self.last=="promote":
                require(state["fenceUID"] and db_promote._lsn(state["flush"])>=db_promote._lsn(state["armed"]["floor"]),
                        "no fence or WAL barrier")
                self.event("promotion-barrier",fenceUID=state["fenceUID"],floor=state["armed"]["floor"],
                           replay=state["flush"],candidate=state["winner"])

    def stop_writer(self,call,r):
        state = r["database"]["failover"]
        node = verify_database(call,r,101)
        starter_evolve.live_witness(call,r["identity"])
        self.event("writer-stop",node=node,uid=state["uid"],generation=state["generation"])
        scale(call,r,state["primary"],state["uid"],1,0)

    def promoted(self,call,r):
        state = r["database"]["failover"]
        node = verify_database(call,r,102)
        proof = v3_evolve._get(call,r,"configmap/shop-pg-g1-election")
        require(proof["immutable"] and proof["data"]["fence"]==state["fenceUID"]
                and proof["data"]["winner"]==state["uid"],"election evidence mismatch")
        self.event("writer-restored",writer=node,generation=state["generation"],orders=102,
                   floor=state["armed"]["floor"],fenceUID=state["fenceUID"])


def run(call,args,journal,join,*,entry_controller=False):
    network = args.database_node.removesuffix("-db")
    require(re.fullmatch("sbi-v3-[0-9a-f]{8}",network) and args.namespace=="lab" and args.name=="shop"
            and args.replica_node==[network+"-b",network+"-w"]
            and json.loads(lab.docker("network","inspect",network))[0]["Internal"],"isolated lab required")
    faults = Faults()
    faults.entry_controller = entry_controller
    starter_manager_smoke.verify(call,args,journal,join,pause_witness=not entry_controller,faults=faults)
    import standard_entry_smoke
    standard_entry_smoke.exercise(call,args,journal,"faults",faults=faults)
    faults.event("entry-controller-complete" if entry_controller else "complete",orders=103)


if __name__=="__main__":
    require(__debug__,"assertions required")
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("--entry-controller",action="store_true",help="skip prior REST deletion and witness pause")
    options = parser.parse_args()
    v3_smoke.run(partial(run,entry_controller=options.entry_controller),evolving=True,starter=True,mixed_mib=2560)
