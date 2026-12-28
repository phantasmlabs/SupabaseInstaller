"""Disposable offline Docker/K3s mixed-pair verification, no host services or cloud access."""
from concurrent.futures import ThreadPoolExecutor
from threading import Event
from unittest.mock import patch

import secrets
import time
import checkpoint
import os
import realtime_member
import worker_guard as guard
from installer_host import digest,encode,decode,publish
import mixed_topology
import runtime_topology
import v3_fault_smoke
import worker_inventory as inventory
import worker_ledger as ledger
import worker_topology as bridge
import managed_runtime_smoke as lab
import mixed_capacity
import project_balance
import realtime_pair
import starter_controller
import starter_evolve
import v3
import v3_dual
import v3_dual_smoke
import v3_evolve
import v3_recovery
import worker_change as change
import worker_services as services


def prepare(call,args,journal,join):
    lab.evolve(call,args,journal,join)
    t=lab.ReleaseLab(call,args,journal.path,journal.read())
    t.enroll()
    t.sql(lab.stage5_realtime_smoke.SEED_EVENTS)
    t.sql("CREATE TABLE orders(id int primary key); GRANT SELECT ON orders TO anon; INSERT INTO orders VALUES (1)")
    t.protect_peers()
    join("witness")
    b,w=args.replica_node
    lab.lab.wait(lambda:bool(call("get","lease/"+w,"-n","kube-node-lease","--ignore-not-found","-o","name")),60)
    starter_evolve.start(call,journal,b,w,role="mixed")
    active=v3_evolve.active(journal)
    assert v3.reconcile(call,active)=="watch" and active.read()["database"]["failover"]["armed"]
    starter_controller.initialize(call,journal,active)


def settings(t,role,field,value):
    call,r=t.call,t.live()
    original=services.deployment(call,r,role)
    for action in ("service","serviceRollback"):
        dep=services.deployment(call,r,role)
        assert dep["spec"]["replicas"]==2
        plan=services.proposal(dep,dict(kind=action,name=field,value=value),None,
                               2 if action=="service" else 3,"a"*64)
        change.patch(call,dep,plan,dry=True)
        prior=services.inspect(call,r,dep,role,plan["after"])[0]
        print("Verified listener and database admission",role,action,flush=True)
        change.patch(call,dep,plan,dry=False)
        v3_dual._healthy(call,r,role,True)
        updated=services.deployment(call,r,role)
        assert change.signature(updated)==change.signature(plan["want"])
        assert services.verified_route(call,r,updated,dict(role=role,route=prior))
    assert services.value_of(updated,field,None)==services.value_of(original,field,None)
    print("Verified dual configuration and rollback",role,flush=True)


def assets(t,r):
    versions={}
    for role in ("auth","storage","realtime","functions","rest"):
        dep=t.get("deployment/shop-"+role)
        m=dep["metadata"]
        versions[role]=dict(uid=m["uid"],annotations=m["annotations"],generation=m["generation"],
                            template=digest(dep["spec"]["template"]))
    target=dict(identity=v3_recovery.bind(r),functionsUID=versions["functions"]["uid"])
    _,source,proof=inventory.inventory(t.call,target,True)
    return dict(versions=versions,source=source,inventory=proof)


class LabWorker(guard.Files):
    """Same grant reader and receipt ledger, isolated user-owned host instead of /var/lib."""
    def __init__(self,t,snapshot):
        r=t.live()
        super().__init__(r["operation"])
        self.home=t.work/"lab-worker"
        self.home.mkdir(mode=0o700)
        self.current=self.home/"current.json"
        self.scope=self.home/"scope.json"
        ledger.initialize(self)
        self.original=dict(protocol=2,target=dict(identity=v3_recovery.bind(r)),journal=self.journal(t.read()),
                           **self.pins(snapshot))
        self.pin=digest(self.original)
        self.put("scope.json",self.original)
        self.put("activation.json",dict(scope=self.pin,identity=digest(self.op),active=dict(
            services={guard.units.MANAGER:secrets.token_hex(16)})))
        publish(self.home/"ready",self.pin.encode())
        previous=digest(None)
        for index,action in enumerate(("install","names","versions","grant"),1):
            allow=sorted(inventory.WRITES) if action=="grant" else None
            budget=dict(parallelism=1,totalMs=65000,idleMs=65000) if allow else None
            event=dict(scope=self.pin,action=action,revision=index,previous=previous,allow=allow,budget=budget,
                       permissions=inventory.grants(action,allow,budget))
            previous=digest(event)
            self.put(str(index)+".json",event)
        assert len(event["permissions"])==22
        self.put("current.json",dict(revision=4,event=previous))
        self.grant=previous

    @staticmethod
    def journal(root):
        return digest(realtime_pair.reviewed_root(root))

    @staticmethod
    def pins(snapshot):
        return dict(revision=2,assets=digest(snapshot),projection=snapshot["inventory"],functions=snapshot["source"])

    def put(self,name,data):
        publish(self.home/name,encode(data))

    def local(self,path,*,private=False,directory=False):
        meta=path.lstat()
        assert path.resolve(strict=True)==path and self.home in path.parents and meta.st_uid==os.geteuid()
        assert private and not meta.st_mode & 0o077 and path.is_dir()==directory
        assert directory or path.is_file() and meta.st_nlink==1
        return path

    def read_scope(self,pin):
        scope=decode(self.local(self.scope,private=True).read_bytes())
        assert digest(scope)==pin==self.pin and scope==self.original
        return scope

    def check(self):
        with patch.object(guard,"trusted",self.local),patch.object(ledger,"trusted",self.local):
            assert digest(self.access(self.pin))==self.grant
            return ledger.Ledger(self,self.read_scope(self.pin))


def approved_transition(t,action,worker):
    root=t.read()
    r=runtime_topology.active(root)
    s=r["database"]["failover"]
    live=assets(t,r)
    log=worker.check()
    assert log.current==worker.pins(live) and log.journal==worker.journal(root)
    expected,targets=bridge.expected(t.call,r,live,action)
    capture={}
    inventory.inventory(t.call,dict(identity=v3_recovery.bind(r),functionsUID=live["versions"]["functions"]["uid"]),
                        True,capture=capture)
    source=capture["maps"][capture["source"]][0]
    plan=dict(kind="topology",scope=log.pin,grant=worker.grant,head=log.head,origin=log.journal,
              source=capture["source"],references={k:digest(v) for k,(v,_) in capture["maps"].items()},
              revision=log.current["revision"],name=action,assets=expected,targets=targets,
              invariant=bridge.invariant(root,action),floor=s["armed"]["floor"],writer=s["uid"],
              generation=s["generation"],candidate=s["armed"]["uids"][s["receiverNames"][0]],timeline=s["armed"]["timeline"])
    token,_=ledger.approval(log.secret,plan)
    def confirm():
        root=t.read()
        r=runtime_topology.active(root)
        ledger.approval(log.secret,plan,token)
        assert worker.check().head==log.head
        bridge.verify_term(plan,t.call,root,r)
        actual=assets(t,r)
        bridge.matching(t.call,r,actual,plan)
        after=worker.pins(actual)
        evidence=dict(grant=worker.grant,source=digest(source),configUID=source["metadata"]["uid"],
                      target=digest(after),journal=worker.journal(root),writer=r["database"]["failover"]["anchor"]["name"])
        with patch.object(ledger,"trusted",worker.local):
            log.begin(plan,token)
            log.prepare(source)
            log.finish(after,evidence)
        verified=worker.check()
        assert verified.current==after and verified.journal==worker.journal(root) and verified.head!=log.head
        print("Verified 22 permissions, signed preimage, live assets and ledger",action,flush=True)
    return confirm


def peer_diagnostics(t):
    state=t.live()["realtimePair"]
    for host,pin in state["members"].items():
        pod=t.get("pod/"+pin["name"])
        status,=pod["status"]["containerStatuses"]
        assert pod["metadata"]["uid"]==pin["uid"] and pod["status"]["podIP"]==pin["ip"]
        assert status["containerID"]==pin["container"]
        process=realtime_member.inspect(t.call,state,host)
        raw=t.call("logs","pod/"+pin["name"],"-c","realtime","--tail=180")
        print("Realtime",host,"stable Pod/container, restarts",status["restartCount"],process.split()[0],
              "database disconnect evidence",any(k in raw for k in (b"Postgrex",b"DBConnection",b"tcp closed",b"connection refused")),
              flush=True)


def exercise(call,args,path,installed,*,election_only=False):
    t=lab.ReleaseLab(call,args,path,installed)
    with checkpoint.controller(path) as owner,ThreadPoolExecutor(1) as pool:
        active=v3_evolve.active(owner)
        ctl=starter_controller.Member(call,installed["pairedController"],args.database_node,active)
        stop=Event()
        def tick():
            with checkpoint.controller_tick(owner):
                assert ctl.step()=="watch"
        def watch():
            while not stop.wait(2):
                try:
                    tick()
                except checkpoint.RuntimeBusy:
                    continue
        tick()
        future=pool.submit(watch)
        try:
            r=t.live()
            seats=r["identity"]["replicas"]
            with patch.object(lab.cluster_join.release,"kubectl",return_value=call):
                project_balance.apply(t.bound,seats[0])
            fn=t.get("deployment/shop-functions")
            change.route(call,r,fn)
            change.capacity_check(call,r,fn,fn)
            print("Verified Functions seats, endpoint identities and surge capacity",flush=True)
            policy=mixed_capacity.Policy(dict(auth=2,storage=2))
            assert mixed_capacity.tick(call,r,policy)==["auth","storage"]
            if not election_only:
                settings(t,"auth","auth.emailRate","17")
                settings(t,"storage","storage.fileLimit","24")
            session=v3_dual_smoke.verify(call,args,t.live(),isolated=True)
            assert not future.done()
            t.action("realtimeRegister")
            worker=LabWorker(t,assets(t,t.live()))
            paired=approved_transition(t,"pair",worker)
            t.action("realtimePair")
            paired()
            assert realtime_pair.verify_active(call,t.live())
            t.action("realtimeInspect")

            assert not future.done()
        finally:
            stop.set()
            future.result()
        tick()
        promoted=approved_transition(t,"election",worker)
        before=t.live()
        s=before["database"]["failover"]
        assert s["generation"]==0 and s["armed"] and not ctl.state["busy"]
        original=t.contents()
        functions=t.get("deployment/shop-functions")
        peer_diagnostics(t)
        v3_fault_smoke.scale(call,before,s["primary"],s["uid"],1,0)
        def elected():
            with checkpoint.controller_tick(owner):
                phase=ctl.step()
            current=t.live()["database"]["failover"]
            print("Election",phase,current["generation"],flush=True)
            if phase=="promote":
                peer_diagnostics(t)
            return phase=="watch" and current["generation"]==1 and current["armed"]
        deadline=time.monotonic()+240
        while not elected():
            assert time.monotonic()<deadline
            time.sleep(1)
        assert ctl.state["term"]==1 and not ctl.state["busy"]
        r=t.live()
        assert mixed_topology.election(call,r)["primary"]==s["uid"]
        for role in ("rest","storage","auth","functions"):
            call("rollout","status","deployment/shop-"+role,"--timeout=120s")
        promoted()
        peer_diagnostics(t)
        assert realtime_pair.verify_active(call,r)
        assert r["realtimePair"]["members"]==before["realtimePair"]["members"]
        assert t.sql("INSERT INTO orders VALUES (2) RETURNING id")=="2"
        runtime_topology.barrier(call,r)
        ref,=r["database"]["failover"]["receiverNames"]
        assert lab.core_pg.sql(call,ref,"supabase_admin","SELECT count(*) FROM orders")== "2"
        assert functions["spec"]==t.get("deployment/shop-functions")["spec"]
        change.route(call,r,functions)
        contents=t.contents()
        assert all(contents.get(k)==v for k,v in original.items() if k!="shop-controller")
        probe="""
        const [rest,fn]=JSON.parse(require('fs').readFileSync(0,'utf8'))
        ;(async()=>{
          const rows=await (await fetch('http://'+rest+':3000/orders?select=id&order=id')).json()
          if(JSON.stringify(rows)!=='[{"id":1},{"id":2}]')throw Error('REST')
          const url='http://'+fn+':9000/customer'
          if((await fetch(url)).status!==401)throw Error('authorization')
          const response=await fetch(url,{headers:{Authorization:'Bearer '+process.env.ANON_KEY}})
          if(await response.text()!=='customer-ok')throw Error('worker')
          console.log('ok')
        })().catch(e=>console.log(e.message))
        """
        hosts=[t.get("service/shop-"+role)["spec"]["clusterIP"] for role in ("rest","functions")]
        assert call("exec","-i","deployment/shop-storage","-c","storage","--","node","-e",probe,
                    body=lab.json.dumps(hosts).encode()).strip()==b"ok"
        v3_dual_smoke.verify(call,args,r,session,isolated=True)
        print("Verified real promotion, replay, original session, object, both CDC slots and peers",flush=True)
        v3_recovery.verify_bound_writer(call,v3_recovery.source(call,t.live()))
        print("Verified paired controller, synchronous writer and Realtime membership",flush=True)


if __name__=="__main__":
    import argparse
    from functools import partial
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--election-only",action="store_true")
    lab.launch(prepare,application_check=partial(exercise,election_only=parser.parse_args().election_only))
