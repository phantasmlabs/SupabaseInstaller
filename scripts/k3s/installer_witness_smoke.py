"""Local Docker/K3s only. Exercise actual mixed pair -> protected witness."""
import copy
import json
import os
import secrets
import tempfile
from unittest.mock import patch
from types import SimpleNamespace

import checkpoint
import compute_nodes
import installer_standard as standard
import installer_trust as trust
import p8_control as lab
import project_health
import starter_controller
import starter_evolve
import standard_config
import v3_evolve
import v3_recovery
import v3_smoke
import worker_services
import worker_release
import worker_guard
import worker_change


def prepare(call,args,journal,join):
    b,w = args.replica_node
    join("mixed")
    starter_evolve.start(call,journal,b,None,role="mixed")
    original = journal.read()
    args.pair = standard.digest(original)
    args.target = dict(identity=v3_recovery.bind(original),
                       system=original["evolution"]["ha"]["database"]["replication"]["identity"]["system"])
    standard.member_check(original,original["evolution"]["ha"],args.target,compute_nodes.discover(call))
    cfg = SimpleNamespace(project=original["name"],namespace=original["namespace"],
                          cluster=original["identity"]["cluster"],operation=original["operation"])
    peer = original["evolution"]["ha"]["identity"]["replicas"][0]
    trust.review_pair(original,peer)
    trust.pending(call,cfg,b,None)
    staged = []
    def capture(script,*,data,timeout):
        assert "systemctl enable --now sbi-starter-peer@" in script
        staged.append(json.loads(data))
    binding = starter_controller.stage_peer(call,capture,cfg,b)
    assert staged==[binding]
    rec = dict(controller=binding,peer=peer,resourceVersion=trust.pending(call,cfg,b,binding["uid"]))
    trust.check_pending(cfg,call,rec)
    assert standard.digest(journal.read())==args.pair
    print("Verified pending peer UID, payload and unchanged pair",flush=True)
    join("witness")
    # Ready can precede the first NodeLease. Wait only for creation,
    # never retry a mismatched or expired lease or an election.
    lab.wait(lambda: bool(call("get","lease/"+w,"-n","kube-node-lease","--ignore-not-found","-o","name")),60)
    nodes = {n["name"]:n for n in compute_nodes.discover(call)}
    rec.update(journal=args.pair,hosts=[dict(host=peer["ip"]),dict(host=nodes[w]["ip"])])
    def register(record,target):
        with patch.object(trust,"admission"):  # systemd/Worker host is outside the K3s lab
            trust.before_start(cfg,call,rec,record,dict(peer,role="mixed"),nodes[w],nodes[w]["uid"])
        record["pairedController"]=binding
    starter_evolve.start(call,journal,b,w,role="mixed",registration=register)
    active = v3_evolve.active(journal)
    assert journal.read()["pairedController"]==binding
    starter_controller.activate(call,binding,active.read())
    print("Pair evolved, controller bound",flush=True)


def exercise(call,args,path,installed):
    ids = installed["identity"]
    cfg = SimpleNamespace(project=installed["name"],namespace=installed["namespace"],operation=installed["operation"],
        cluster=ids["cluster"],namespace_uid=ids["namespaceUID"],server=ids["db"]["ip"])
    def linearizable():
        return lab.docker("exec",args.database_node,"wget","-T2","-qO-","http://127.0.0.1:2381/readyz/linearizable_read").strip()=="ok"
    with tempfile.TemporaryDirectory(dir=path.parent) as repo:
        from pathlib import Path
        v3_recovery.verify_writer(call,installed["evolution"]["ha"],Path(repo),args.target["system"],initialize=True)
    with checkpoint.controller(path) as owner:
        active = v3_evolve.active(owner)
        member = starter_controller.Member(call,installed["pairedController"],args.database_node,active)
        pins = []
        for i in range(2):
            with checkpoint.controller_tick(owner):
                assert member.step()=="watch"
            with checkpoint.runtime_preview(path) as lease:
                root = lease.read()
                r = root["evolution"]["ha"]
                nodes = compute_nodes.discover(call)
                standard.member_check(root,r,args.target,nodes)
                health = project_health.sample(cfg,call,root,read=linearizable)
                pins.append(standard.topology_pin(call,root,r,health,lease))
                if not i:
                    assert standard.pair_origin(root)==args.pair
                    # Use the real cluster epoch and witness UID for the three
                    # pinned Worker units. No systemd changes on the Docker host.
                    files = worker_guard.Files(cfg.operation,kit=Path("/opt/sbi-lab"))
                    base = dict(journal=args.pair,baseRuntime=dict(automatic=False),
                                protocol=2,realtimeRecovery=1,gid=301)
                    change = dict(origin=args.pair,journal=pins[0],node=r["identity"]["witness"])
                    following = dict(base,handoffs=[dict(witness=change)])
                    worker_release.carry_witness(following,following["handoffs"])
                    def units(scope):
                        return {worker_release.worker.SYSTEM/k:v for k,v in files.definitions(scope).items()}
                    worker_release.verify_repin(files,standard.digest(base),standard.digest(following),
                                                units(base),units(following))
                    assert following["witness"]["node"]["uid"]==next(
                        n["uid"] for n in nodes if n["name"]==args.replica_node[1])
                    v3_recovery.verify_bound_writer(call,r)
                    worker_services.writer_check(call,r)
                    fn = json.loads(call("get","deployment/"+r["name"]+"-functions","-o","json"))
                    permission = standard_config.policy(args.target["identity"],"https://api.example.org",
                        fn["metadata"]["uid"],args.target["system"])
                    view = standard_config.read(call,r,permission)
                    assert view["revision"]==view["applied"]
                    auth = json.loads(call("get","deployment/"+r["name"]+"-auth","-o","json"))
                    req = dict(name="auth.emailRate",kind="service",value="17")
                    plan = worker_services.proposal(auth,req,None,view["revision"]+1,secrets.token_hex(32))
                    worker_change.patch(call,auth,plan,dry=True)
                    changed = copy.deepcopy(nodes)
                    changed[0]["uid"]="replaced"
                    try:
                        standard.member_check(root,r,args.target,changed)
                    except standard.Stop:
                        pass
                    else:
                        raise AssertionError("accepted changed voter")
                print("verified voters",health["voters"],"sync",health["sync"],"controller",health["controller"],flush=True)
        assert pins[0]==pins[1]
        print("PASS: protected admission, config view, writer, renewal and UID rejection",flush=True)


if __name__=="__main__":
    os.umask(0o077)
    v3_smoke.run(prepare,evolving=True,starter=True,mixed_mib=2560,witness_mib=2048,bind_images=True,after_evolution=exercise)
