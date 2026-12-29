"""Disposable V3 test, native HA with one registered reader."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import json
import threading
import time
import checkpoint
import managed_runtime_smoke as test
from compute import require
import core_pg
import runtime_topology
import v3


def access(t,source,count=1):
    addr=t.get("service/shop-read")["spec"]["clusterIP"]
    script="""
    const [addr,expect,n,orders]=JSON.parse(require("fs").readFileSync(0,"utf8"))
    async function get(name,src,rows){
      const response=await fetch('http://'+addr+':3000/'+name+'?select=id&order=id')
      const data=await response.json()
      if(!response.ok || response.headers.get('x-sbi-read-source')!==src ||
         data.length!==rows || !data.every((r,i)=>r.id===i+1))throw Error(name)
    }
    ;(async()=>{
      for(let i=0;i<n;i++)await get('catalog_items',expect,1)
      if(n===1)await get('orders','primary',orders)
      console.log('ok')
    })().catch(e=>console.log('failed'))
    """
    body=json.dumps([addr,source,count,t.orders]).encode()
    require(t.call("exec","-i","deployment/shop-storage","-c","storage","--","node","-e",script,
                   body=body,timeout=25).strip()==b"ok","unexpected read router, source or row count")


def arm(t,controller,readers):
    def tick():
        with checkpoint.controller_tick(controller):
            state=v3.readers_tick(t.call,controller.read(),readers)
        require(set(state["healthy"])<={"shop-ro-1"} and set(state["slots"])<={"shop-ro-1"},"foreign reader")
        return state
    with checkpoint.controller_tick(controller):
        v3.reconcile(t.call,controller)
        require(controller.read()["database"]["failover"].get("armed"),"HA was not armed")
    runtime_topology.observe(t.call,t.live())
    require(not tick()["members"],"existing reader")
    access(t,'primary')
    # Two consecutive demand windows. Use a bounded sequence of small
    # reads, with no parallel clients, and stop at first admission.
    for _ in range(4):
        access(t,'primary',10)
        state=tick()
        if state["members"]:
            break
    require(state["members"],"read threshold was not met")
    name="shop-ro-1"
    t.call("rollout","status","deployment/"+name,"--timeout=130s")
    for _ in range(16):
        state=tick()
        if state["healthy"]==[name]:
            break
        time.sleep(1)
    require(state["healthy"]==[name] and state["members"][0]["phase"]=="active","reader was not admitted")
    t.reader=state["slots"][name]
    verify_reader(t)
    print("Registered read slot. Two synchronous replicas, separate read-only replica and primary-only orders.",flush=True)


def verify_reader(t):
    name="shop-ro-1"
    require(t.get("deployment/"+name)["metadata"]["uid"]==t.reader,"reader replaced")
    require(core_pg.sql(t.call,name,"supabase_admin",
            "SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'")== "t","unsafe read slot")
    require(t.sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum'")=="2","lost quorum")
    access(t,name)


@contextmanager
def native_watch(t):
    """The real journal, directory interlock and actual writer and reader ticks in this process."""
    stop=threading.Event()
    def validate(root):
        runtime_topology.controller_source(root,t.bound.cluster)
    with checkpoint.controller(t.path,validate=validate) as journal,checkpoint.locked(t.path/"readers") as readers:
        arm(t,journal,readers)
        def run():
            while not stop.is_set():
                try:
                    with checkpoint.controller_tick(journal):
                        v3.reconcile(t.call,journal)
                        s=journal.read()["database"]["failover"]
                        require(s["phase"]=="watch" and s["armed"] and not s.get("failures"),"unexpected term")
                    with checkpoint.controller_tick(journal):
                        state=v3.readers_tick(t.call,journal.read(),readers)
                        require(state["healthy"]==["shop-ro-1"] and state['slots']=={"shop-ro-1":t.reader},
                                "read replica no longer healthy")
                except checkpoint.RuntimeBusy:
                    pass
                stop.wait(2)
        with ThreadPoolExecutor(1) as pool:
            job=pool.submit(run)
            try:
                yield job
            finally:
                stop.set()
                job.result()


def exercise(call,args,path,installed):
    t=test.ReleaseLab(call,args,path,installed)
    t.metrics()
    t.enroll()
    t.seed()
    t.create_scalers()
    with native_watch(t) as job:
        for action in ("services","rollback"):
            if job.done():
                job.result()
            t.change(action)
            runtime_topology.observe(t.call,t.live())
            if job.done():
                job.result()
            verify_reader(t)
            print("Rechecked reader and original slot after",action,flush=True)

def initial(call,args,journal):
    root=journal.read()
    runtime_topology.controller_source(root,args.authorize_cluster)
    require(root["identity"]["readers"] and root["readerKeysUID"] and root["readRouteUID"]
            and len(root["receiverUIDs"])==2 and not root["database"]["failover"].get("armed"),
            "expected a fresh HA installation with a reader slot")


if __name__=="__main__":
    test.launch(initial,after_install=exercise)
