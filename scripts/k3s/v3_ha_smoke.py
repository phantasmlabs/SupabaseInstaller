"""Local V3 synchronous takeover drill. Never accesses the host kubeconfig."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
import json
from pathlib import Path
import sys
import threading
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
from compute import require
import core_apps_smoke
import core_pg
import p8_control as lab
import p8_upgrade
import v3
import v3_metrics
import v3_smoke


def management_loss(call,args,journal):
    """Disconnect a private management probe, then isolate the writer's data NIC."""
    from subprocess import CalledProcessError
    old=args.database_node
    net=old+"-management"
    attempts=0
    def service():
        obj=json.loads(call("get","service/shop-pg","-o","json"))
        return obj["metadata"]["uid"],obj["spec"]["selector"]
    def state():
        return journal.read()["database"]["failover"]
    def sql(query,target="shop-pg"):
        return core_pg.sql(call,target,"supabase_admin",query)
    def reachable():
        try:
            lab.docker("exec",old,"wget","-T","1","-qO-",url,timeout=6)
            return True
        except CalledProcessError as exc:
            if exc.returncode!=1:
                raise
            return False
    def transport(node,argv,body):
        nonlocal attempts
        require(node["name"]==old and not reachable(),"unexpected retirement path")
        attempts+=1
        raise ValueError("management retirement not confirmed")
    with ExitStack() as stack:
        lab.docker("network","create","--internal",net)
        stack.callback(lab.docker,"network","rm",net)
        lab.docker("network","connect",net,old)
        stack.callback(lab.docker,"network","disconnect",net,old)
        cid=lab.docker("run","-d","--pull=never","--network",net,"python:3.13-slim",
                       "python","-m","http.server","8080","--directory","/tmp")
        stack.callback(lab.docker,"rm","-fv",cid)
        addr=json.loads(lab.docker("inspect",cid))[0]["NetworkSettings"]["Networks"][net]["IPAddress"]
        url="http://"+addr+":8080/"
        lab.wait(reachable,seconds=12)
        identity=service()
        require(v3.reconcile(call,journal,transport=transport)=="watch","writer not ready")
        initial=state()
        require(initial.get("armed") and initial["armed"]["container"] and
                initial["anchor"]["name"]==old,"writer not armed")
        lab.docker("network","disconnect",net,cid)
        require(not reachable(),"management path still available")
        require(v3.reconcile(call,journal,transport=transport)=="watch","healthy writer moved")
        sql("CREATE TABLE management_probe AS SELECT 1 AS id")
        print("management disconnected, synchronous write succeeded",flush=True)
        with ExitStack() as rules:
            for chain,direction in (("PREROUTING","-i"),("OUTPUT","-o")):
                rule=("exec",old,"iptables","-t","raw")
                match=(chain,direction,"eth0","-j","DROP")
                lab.docker(*rule,"-I",*match)
                rules.callback(lab.docker,*rule,"-D",*match)
            start=time.monotonic()
            while attempts<3 or time.monotonic()-start<20:
                require(time.monotonic()-start<100,"retirement not attempted")
                try:
                    v3.reconcile(call,journal,transport=transport)
                except ValueError as exc:
                    if str(exc) not in ("management retirement not confirmed",
                                        "probe inconclusive while Kubernetes reports a healthy writer"):
                        raise
                s=state()
                require(s["phase"] in ("watch","fence") and not s.get("fenceUID") and
                        s["generation"]==initial["generation"] and s["primary"]==initial["primary"]
                        and service()==identity,"promotion without retirement")
                time.sleep(.5)
            require(s["phase"]=="fence" and s.get("retiring"),"missing retirement barrier")
            for peer in initial["receiverNames"]:
                require(sql("SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'",peer)=="t",
                        "peer promoted without retirement")
            dep=json.loads(call("get","deployment/shop-pg","-o","json"))
            require(dep["spec"]["replicas"]==1 and dep["metadata"]["uid"]==initial["uid"],"writer replaced")
        # An uncertain retirement stays fenced. Never clear the journal to resume.
        lab.docker("network","connect",net,cid)
        addr=json.loads(lab.docker("inspect",cid))[0]["NetworkSettings"]["Networks"][net]["IPAddress"]
        url="http://"+addr+":8080/"
        lab.wait(reachable,seconds=15)
        # The independent probe can return before the kubelet tunnel over
        # the data NIC. Only retry a read-only transport probe here.
        def writer_reachable():
            try:
                return sql("SELECT 1")=="1"
            except RuntimeError as exc:
                if str(exc)!="kubectl failed: exec -i deployment/shop-pg":
                    raise
                return False
        lab.wait(writer_reachable,seconds=90)
        system=journal.read()["database"]["replication"]["identity"]["system"]
        peers=initial["receiverNames"]
        require(len(peers)==2 and initial["primary"] not in peers,"missing registered standbys")
        core_pg.wait_replay(call,sql,initial["primary"],initial["followers"],peers,system,True)
        require(sql("""SELECT id FROM management_probe WHERE NOT pg_is_in_recovery()
            AND current_setting('transaction_read_only')='off'
            AND current_setting('synchronous_commit') IN ('on','remote_apply')""")=="1"
            and sql("SHOW synchronous_standby_names")==core_pg.SYNC,"original synchronous writer lost")
        for peer in peers:
            require(sql("""SELECT id FROM management_probe WHERE pg_is_in_recovery()
                AND current_setting('transaction_read_only')='on'""",peer)=="1",
                "standby not read-only or missing the original transaction")
        current=state()
        require(current==s and service()==identity and
                json.loads(call("get","deployment/shop-pg","-o","json"))["metadata"]["uid"]==initial["uid"],
                "writer binding or unresolved retirement changed after reconnection")
        print("management loss passed",json.dumps(dict(attempts=attempts,phase=s["phase"],
              generation=s["generation"],readOnlyPeers=len(peers),restoredQuorum=2,
              originalTransactionCopies=3,writerUnchanged=True)),flush=True)


def require_readbacks(durations,rounds):
    require(rounds>0 and len(durations)==rounds,"incomplete REST readback timing")
    for number,seconds in enumerate(durations,1):
        require(0<seconds<20,f"round {number}: REST commit and readback must take less than 20s")


def verify(call,args,journal,partition,rounds=1,delay_rejoin=False,traffic=None):
    old=args.database_node
    readbacks=[]
    def sql(query,target="shop-pg"):
        return core_pg.sql(call,target,"supabase_admin",query)
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    def transport(node,argv,body):
        require(node["name"]==old,"unexpected fence target")
        return p8_upgrade.docker("exec","-i",old,"sh","-s","--",*argv,data=body).encode()
    def isolate(action,node=None):
        node=node or old
        for chain,direction in (("PREROUTING","-i"),("OUTPUT","-o")):
            lab.docker("exec",node,"iptables","-t","raw",action,chain,direction,"eth0","-j","DROP")
    @contextmanager
    def disconnected_peers():
        require(len(set(args.replica_node))==len(args.replica_node)==2 and old not in args.replica_node,
                "two distinct standby hosts required")
        with ExitStack() as rules:
            for peer in args.replica_node:
                for chain,direction in (("PREROUTING","-i"),("OUTPUT","-o")):
                    rule=("exec",peer,"iptables","-t","raw")
                    match=(chain,direction,"eth0","-j","DROP")
                    lab.docker(*rule,"-I",*match)
                    rules.callback(lab.docker,*rule,"-D",*match)
            yield
    def check_sync(writer,count):
        require(sql("SHOW synchronous_standby_names",writer)==core_pg.SYNC,"quorum changed")
        require(sql("SHOW synchronous_commit",writer) in ("on","remote_apply"),"commit weakened")
        require(sql("""SELECT count(*) FROM pg_stat_replication JOIN pg_stat_ssl USING(pid)
            WHERE state='streaming' AND sync_state='quorum' AND ssl""",writer)==str(count),"TLS quorum missing")
    check_sync("shop-pg",2)
    sql("CREATE TABLE orders(id int PRIMARY KEY); GRANT SELECT, INSERT ON orders TO anon")
    if not partition:
        # A successful SQL acknowledgement must wait until at least one peer
        # can flush WAL. Observe the actual wait, never infer it from elapsed time.
        with ThreadPoolExecutor(1) as pool:
            with disconnected_peers():
                commit=pool.submit(sql,"SET application_name='v3_probe'; INSERT INTO orders VALUES (1)")
                lab.wait(lambda:sql("SELECT count(*) FROM pg_stat_activity WHERE application_name='v3_probe' AND wait_event='SyncRep'")=="1",seconds=12)
                require(not commit.done(),"commit returned without a peer")
            commit.result(timeout=45)
            lab.wait(lambda:sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum' AND state='streaming'")=="2",seconds=45)
            print("commit blocked at SyncRep until network recovery",flush=True)
    else:
        sql("INSERT INTO orders VALUES (1)")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    rest="http://"+get("service/shop-rest")["spec"]["clusterIP"]+":3000/orders?select=id&order=id.asc"
    def read_orders(count):
        expected=[{"id":i} for i in range(1,count+1)]
        from subprocess import CalledProcessError
        deadline=time.monotonic()+90
        while time.monotonic()<deadline:
            try:
                if json.loads(lab.docker("exec",args.application_node,"wget","-T","1","-qO-",rest))==expected:
                    return
            except CalledProcessError:
                pass
            time.sleep(.15)
        raise RuntimeError("REST readback timeout")
    read_orders(1)
    if traffic and not partition:
        traffic.standby_loss(journal.read()["database"]["failover"], disconnected_peers)
        check_sync("shop-pg",2)
    def tenant_ready():
        ip=get("service/shop-realtime")["spec"]["clusterIP"]
        # A listening TCP socket can precede the CDC connection. Poll only
        # this read-only health check, never replay login or order writes.
        probe="""fetch('http://'+process.argv[1]+':4000/api/tenants/realtime-dev/health',{
          headers:{Authorization:'Bearer '+process.env.ANON_KEY},signal:AbortSignal.timeout(2500)
        }).then(async r=>console.log(r.ok && (await r.json()).data.healthy))
          .catch(()=>console.log(false))"""
        def healthy():
            try:
                return call("exec","deployment/shop-storage","-c","storage","--","node","-e",
                            probe,ip,timeout=6).strip()==b"true"
            except RuntimeError:
                return False
        lab.wait(healthy,seconds=60)
    tenant_ready()
    session=core_apps_smoke.verify(call,"shop-storage",None)
    service=get("service/shop-pg")["metadata"]["uid"]
    stop=threading.Event()
    started=time.monotonic()
    def watch():
        previous=None
        failures=0
        while not stop.is_set():
            try:
                phase=v3.reconcile(call,journal,transport=transport if partition or rounds>1 else None)
                failures=0
                if traffic:
                    traffic.phase(phase)
                if phase!=previous:
                    print("phase",phase,round(time.monotonic()-started,2),flush=True)
                    previous=phase
            except (ValueError,RuntimeError,TimeoutError) as exc:
                failures+=1
                if failures==1:
                    print("retry",type(exc).__name__,str(exc)[:130],flush=True)
                if failures>60:
                    raise
            else:
                if phase not in ("watch","returning"):
                    continue
            stop.wait(.5)
    with ThreadPoolExecutor(1) as worker:
        future=worker.submit(watch)
        def wait_for(predicate):
            deadline=time.monotonic()+600
            while True:
                if future.done():
                    future.result()
                    raise RuntimeError("controller exited")
                state=journal.read()["database"].get("failover",{})
                if predicate(state):
                    return state
                require(time.monotonic()<deadline,"controller timeout "+str(state.get("phase")))
                time.sleep(.1)
        try:
            for index in range(rounds):
                state=wait_for(lambda s:s.get("armed") and (not partition or s["armed"].get("container")))
                old=state["anchor"]["name"]
                writer=state["primary"]
                offset=103*index
                sql(f"INSERT INTO orders SELECT generate_series({offset+(2 if index==0 else 1)},{offset+100})",writer)
                if traffic:
                    traffic.start(index,partition,writer)
                started=time.monotonic()
                if traffic:
                    traffic.injected=started
                if partition:
                    isolate("-I")
                else:
                    call("scale","deployment/"+writer,"--replicas=0")
                print("injected","partition" if partition else "stop",flush=True)
                state=wait_for(lambda s:s.get("phase") in ("returning","finish") or s.get("generation")==index+1)
                writer=state["winner"]
                # Use the original URL and a client independent of pods being restarted.
                # Never retry an uncertain POST, even if reading the response fails.
                read_orders(offset+100)
                result=lab.docker("exec",args.application_node,"wget","-T","5","-qO-",
                    "--header=Content-Type: application/json","--header=Prefer: return=representation",
                    '--post-data='+json.dumps(dict(id=offset+101)),rest.split("?")[0])
                require(json.loads(result)==[{"id":offset+101}],"unexpected REST response")
                read_orders(offset+101)
                elapsed=time.monotonic()-started
                readbacks.append(elapsed)
                print("REST commit and readback",round(elapsed,3),"under20s",elapsed<20,flush=True)
                require(get("service/shop-pg")["metadata"]["uid"]==service,"writer service replaced")
                require(sql(f"SELECT count(*) FROM orders WHERE id={offset+101}",writer)=="1","REST write missing")
                if partition:
                    check_sync(writer,1)
                sql(f"INSERT INTO orders VALUES({offset+102})",writer)
                read_orders(offset+102)
                print("confirmed writes recovered, new synchronous SQL and REST writes verified",round(time.monotonic()-started,2),flush=True)
                if partition:
                    isolate("-C")
                    # Keep only the retired node's DB path unreachable after
                    # restoring the control plane. A new connection must time out
                    # without waiting for the full kernel SYN retry budget.
                    def block_db(flag):
                        lab.docker("exec",old,"iptables","-t","raw",flag,"PREROUTING",
                                   "-p","tcp","--dport","5432","-j","DROP")
                    if delay_rejoin:
                        block_db("-I")
                    isolate("-D")
                    if delay_rejoin:
                        try:
                            ref=state["nextReceivers"][1]
                            def retry_seen():
                                items=get("pods")["items"]
                                return any(c["name"]=="postgres" and c["restartCount"]>0
                                    for pod in items if pod["metadata"].get("labels",{}).get("sbi-standby")==ref
                                    for c in pod["status"].get("containerStatuses",[]))
                            lab.wait(retry_seen,seconds=70)
                            print("retired host blocked on port 5432, backup retry observed",flush=True)
                        finally:
                            block_db("-D")
                state=wait_for(lambda s:s.get("generation")==index+1 and s.get("armed"))
                restored=time.monotonic()
                if traffic:
                    traffic.sample_end(writer,restored)
                require(state["followers"][1]["name"]==old and state["anchor"]["name"]!=old,"old primary missing")
                check_sync(writer,2)
                sql(f"INSERT INTO orders VALUES({offset+103})",writer)
                for replica in state["receiverNames"]:
                    require(sql("SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'",replica)=="t","writable replica")
                    lab.wait(lambda:sql(f"SELECT count(*) FROM orders WHERE id BETWEEN 1 AND {offset+103}",replica)==str(offset+103),seconds=45)
                if traffic:
                    traffic.finish(state,restored)
                read_orders(offset+103)
                v3_metrics.wait_ready(call,"shop")
                for role in ("rest","auth","storage","realtime"):
                    call("rollout","status","deployment/shop-"+role,"--timeout=120s")
                tenant_ready()
                session=core_apps_smoke.verify(call,"shop-storage",session)
                print(f"V3 HA integrity verified for {offset+103} orders, old primary read-only, 2 TLS replicas, original apps and metrics",flush=True)
                partition=not partition
        finally:
            stop.set()
            if traffic:
                traffic.close()
    return readbacks


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--partition",action="store_true")
    parser.add_argument("--rounds",type=int,choices=range(1,7),default=1,help="alternate stop and network partition across terms")
    parser.add_argument("--delay-rejoin",action="store_true",help="blackhole the returning host database port until retry")
    parser.add_argument("--management-loss",action="store_true",help="verify blocked promotion without a retirement receipt")
    args=parser.parse_args()
    if args.management_loss:
        if args.partition or args.rounds!=1 or args.delay_rejoin:
            parser.error("management loss is a standalone drill")
        v3_smoke.run(management_loss,bind_images=True)
        sys.exit(0)
    def check(call,options,journal):
        times=verify(call,options,journal,args.partition,args.rounds,args.delay_rejoin)
        require_readbacks(times,args.rounds)
    v3_smoke.run(check)
