"""Disposable V3 HA lab. Keep the same REST client running across each takeover."""
import argparse
from collections import Counter
import ipaddress
import json
import math
from pathlib import Path
import subprocess
import sys
import threading
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
from compute import require
import core_pg
import p8_control as lab
import v3_capacity
import v3_compare
import v3_ha_smoke
import v3_smoke

# The token seed arrives once over stdin. Never include it in argv or receipts.
# Keep offering traffic on a timer even while earlier requests await a response.
CLIENT = r"""
const lines=require('readline').createInterface({input:process.stdin})
let done=false
lines.on('close',()=>{done=true})
lines.once('line',async key=>{
 process.env.AUTH_JWT_SECRET=Buffer.from(key,'base64').toString()
""" + v3_capacity.USERS + r"""
 const emit=x=>console.log(JSON.stringify(x))
 async function query(path,headers,body){
   const response=await fetch(addr+path,{headers,method:body?'POST':'GET',
     body:body&&JSON.stringify(body),signal:AbortSignal.timeout(3500)})
   if(!response.ok)throw Error(String(response.status))
   return response.json()
 }
 async function request(j){
   const {headers,sub}=users[j%1000], sku=1+(j*7919)%50000
   const kind=['buy','catalog','orders','catalog','orders','buy','catalog','catalog','orders','catalog'][j%10]
   const oid=kind==='buy'?randomUUID():null
   emit({j,kind,oid,sub,sku})
   let status='ok',readback=false
   try {
     if(oid){
       const result=await query('rpc/p5_buy',headers,{sku,oid})
       if(result!==oid)throw Error('invalid')
       emit({j,ack:true})
       const rows=await query('p5_orders?id=eq.'+oid,headers)
       if(rows.length!==1 || rows[0].id!==oid || rows[0].customer!==sub ||
          rows[0].product!==sku || rows[0].amount!==100+sku%9900)throw Error('invalid')
       readback=true
     }else if(kind==='orders'){
       const rows=await query('p5_orders?order=placed_at.desc&limit=10',headers)
       if(rows.length!==10 || !rows.every(r=>r.customer===sub))throw Error('invalid')
     }else{
       const rows=await query('p5_products?category=eq.'+sku%100+'&order=id&limit=12',headers)
       if(rows.length!==12 || !rows.every(r=>r.category===sku%100))throw Error('invalid')
     }
   } catch(e){
     status=e.name==='TimeoutError'?'timeout':/^\d{3}$|^invalid$/.test(e.message)?e.message:'transport'
   }
   emit({j,status,readback})
 }
 const sleep=ms=>new Promise(r=>setTimeout(r,ms))
 const jobs=[]
 for(let j=0;!done && j<12000;j+=10){
   for(let i=0;i<10;i++){jobs.push(request(j+i));await sleep(50)}
 }
 await Promise.all(jobs)
 lines.close()
})
"""

ORDERS = """SELECT coalesce(json_agg(json_build_array(id,customer,product,amount)),'[]')
 FROM public.p5_orders WHERE NOT fixture"""


def reconcile(sent, rows, audit):
    expected={r["oid"]:r for r in sent}
    require(len(expected)==len(sent) and None not in expected,"repeated order key")
    actual=set()
    for oid,sub,sku,amount in rows:
        require(oid not in actual and oid in expected,"duplicate or unissued order")
        r=expected[oid]
        require((sub,sku,amount)==(r["sub"],r["sku"],100+r["sku"]%9900),"order content mismatch")
        actual.add(oid)
    require(audit["orders"]==len(actual) and audit["inventory"] is True and audit["history"]==100000,
            "inventory or historical orders changed")
    for r in sent:
        require("status" in r and r["status"]!="invalid","incomplete response or wrong payload")
        require(r["status"]!="ok" or r.get("ack") and r.get("readback"),"missing acknowledgement or readback")
        require(not r.get("ack") or r["oid"] in actual,"acknowledged order missing")
    return actual


def metrics(rows,duration=None):
    if duration is None:
        duration=max(r["end"] for r in rows)-min(r["start"] for r in rows)
    times=sorted((r["end"]-r["start"])*1000 for r in rows if r["status"]=="ok")
    require(duration>0,"empty commerce window")
    return dict(seconds=round(duration,3),requests=len(rows),success=len(times),failed=len(rows)-len(times),
                timeouts=sum(r["status"]=="timeout" for r in rows),successRps=round(len(times)/duration,2),
                p95Ms=round(times[math.ceil(.95*len(times))-1],2) if times else None,
                p99Ms=round(times[math.ceil(.99*len(times))-1],2) if times else None)


def fault_resources(before,after,peaks,window):
    # The promoted pool has its own epoch. Never subtract the old writer's
    # cumulative wait or report a missing sample as zero.
    require(after["wal"]>=before["wal"] and all(math.isfinite(v) and v>=0 for v in
            (before["wait"],after["wait"])),"invalid fault counters")
    return dict(**v3_compare.host_delta(before,after),
        walLsnAdvanceBytes=after["wal"]-before["wal"],endReplayLagBytes=after["lag"],
        poolWaitSecondsByWriter=dict(retiredAtStart=before["wait"],promotedAtEnd=after["wait"]),
        prometheusMax=peaks,estimatedCostPer1000=None,
        costPer1000AtHourlyRateOne=window["seconds"]/3.6/window["success"] if window["success"] else None)


def standby_result(orders,actual,blocked,reconnecting,restored):
    """Only classify requests started after both paths were disconnected."""
    during=[r for r in orders if blocked<=r["start"]<reconnecting]
    require(any(r["end"]<blocked and r["readback"] for r in orders) and
            any(r["start"]>=restored and r["readback"] for r in orders),
            "missing commerce readback before or after standby loss")
    require(all(not r.get("ack") or r["ackAt"]>=reconnecting for r in during),
            "order acknowledged while both standby paths were down")
    timed=[r for r in during if r["status"]=="timeout" and r["end"]<reconnecting]
    require(timed,"missing order timeout during standby loss")
    committed=sum(r["oid"] in actual for r in timed)
    return dict(submittedWhileDisconnected=len(during),timeoutsWhileDisconnected=len(timed),
                timeoutCommitted=committed,timeoutAbsent=len(timed)-committed)


class Traffic:
    def __init__(self,call,args,output):
        self.call,self.args,self.output=call,args,output
        self.all_orders=[]
        self.proc=None
        self.injected=None
        self.rounds=[]
        self.standby=None
        self.current=None

    def phase(self,value):
        if self.injected is not None:
            self.times.setdefault(value,time.monotonic())

    def start(self,index,partition,writer):
        self.times={}
        self.before=writer
        self.kind="business-network" if partition else "database-stop"
        if index is None:
            self.kind="both-standbys"
        self.current=dict(fault=self.kind,reconciled=False)
        self.rows={}
        self.ready=threading.Event()
        ip=ipaddress.IPv4Address(json.loads(self.call("get","service/shop-rest","-o","json"))["spec"]["clusterIP"])
        require(ip.is_private and self.args.meter_node.startswith("sbi-v3-"),"private lab only")
        key=self.call("get","secret/shop-api","-o","jsonpath={.data.PGRST_JWT_SECRET}")
        require(key and b"\n" not in key,"missing signing key")
        suffix=".standbys.jsonl" if index is None else f".round-{index+1}.jsonl"
        self.log=self.output.with_suffix(suffix).open("x")
        self.thread=None
        self.error=None
        self.proc=subprocess.Popen(["docker","run","--rm","--pull=never","-i","--read-only",
            "--network","container:"+self.args.meter_node,"--user","node","--cap-drop=ALL",
            "node:24-alpine","node","-e",CLIENT,str(ip),json.dumps(dict(seconds=240))],stdin=subprocess.PIPE,stdout=subprocess.PIPE)
        def collect():
            try:
                for line in self.proc.stdout:
                    now=time.monotonic()
                    event=json.loads(line)
                    self.log.write(json.dumps(dict(event,at=now))+"\n")
                    self.log.flush()
                    j=event["j"]
                    if "kind" in event:
                        require(j not in self.rows,"repeated request")
                        self.rows[j]=dict(event,start=now)
                    else:
                        row=self.rows[j]
                        row.update(event)
                        if event.get("ack"):
                            row["ackAt"]=now
                        if "status" in event:
                            row["end"]=now
                            if row["readback"] and j>=10:
                                self.ready.set()
            except Exception as exc:
                self.error=exc
                self.ready.set()
        self.thread=threading.Thread(target=collect)
        self.thread.start()
        self.proc.stdin.write(key+b"\n")
        self.proc.stdin.flush()
        require(self.ready.wait(25) and not self.error,"no pre-fault commerce readback")

        self.sample_start=time.monotonic()
        self.initial=dict(**v3_compare.host_counters(self.call,self.args,components_enabled=False),
                          **v3_compare.database_counters(self.call,writer))

    def sample_end(self,writer,restored):
        self.final=dict(**v3_compare.host_counters(self.call,self.args,components_enabled=False),
                        **v3_compare.database_counters(self.call,writer))
        self.overhang=time.monotonic()-restored
        self.peaks=v3_compare.peaks(self.call,time.monotonic()-self.injected)

    def close(self):
        if not self.proc:
            return
        proc=self.proc
        try:
            proc.stdin.close()
            proc.wait(timeout=15)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()
            if self.thread:
                self.thread.join()
            proc.stdout.close()
            self.log.close()
            self.proc=None
        if self.error:
            raise self.error
        require(proc.returncode==0,"load client failed")

    def settle(self,state,start,restored):
        rows=list(self.rows.values())
        require(rows and list(self.rows)==list(range(len(rows))) and len(rows)%10==0 and all(r.get("status") and r["status"]!="invalid" for r in rows),
                "incomplete request ledger or invalid response")
        orders=[r for r in rows if r["oid"]]
        self.all_orders.extend(orders)
        writer=state["primary"]
        def sql(query,target=writer):
            return core_pg.sql(self.call,target,"supabase_admin",query)
        audit=json.loads(sql(v3_capacity.AUDIT))
        actual=reconcile(self.all_orders,json.loads(sql(ORDERS)),audit)
        peers=state["receiverNames"]
        require(len(set(peers))==len(peers)==2 and writer not in peers,"two distinct standby digests required")
        for peer in peers:
            lab.wait(lambda:json.loads(sql(v3_capacity.AUDIT,peer))==audit,seconds=30)
        with Path(self.log.name).open("a") as ledger:
            ledger.write(json.dumps(dict(injected=start,phases=self.times,restored=restored))+"\n")
            for r in orders:
                ledger.write(json.dumps(dict(j=r["j"],oid=r["oid"],committed=r["oid"] in actual))+"\n")
        return orders,actual

    def standby_loss(self,state,disconnected_peers):
        writer=state["primary"]
        require(not self.all_orders and state["phase"]=="watch" and state["generation"]==0,
                "initial synchronous cluster required")
        def sql(query):
            return core_pg.sql(self.call,writer,"supabase_admin",query)
        def waiting():
            return int(sql("""SELECT count(*) FROM pg_stat_activity
                WHERE wait_event='SyncRep' AND usename='authenticator'"""))
        try:
            self.start(None,False,writer)
            start=time.monotonic()
            with disconnected_peers():
                blocked=time.monotonic()
                self.times["bothDisconnected"]=blocked
                lab.wait(lambda:waiting()>0,seconds=12)
                self.times["syncRep"]=time.monotonic()
                # Keep the two paths down beyond the unmodified client deadline.
                time.sleep(4.5)
                waiters=waiting()
                require(waiters>0,"REST transactions did not wait for synchronous flush")
                reconnecting=time.monotonic()
                self.times["reconnecting"]=reconnecting
            lab.wait(lambda:waiting()==0 and sql("""SELECT count(*) FROM pg_stat_replication
                JOIN pg_stat_ssl USING(pid) WHERE state='streaming' AND sync_state='quorum' AND ssl""")=="2",
                seconds=45)
            restored=time.monotonic()
            self.times["syncRestored"]=restored
            # Wait for a fresh response, not one from a request queued before restoration.
            lab.wait(lambda:any(r["start"]>=restored and r.get("readback") for r in list(self.rows.values())),
                     seconds=20)
        finally:
            self.close()
        orders,actual=self.settle(state,start,restored)
        result=standby_result(orders,actual,blocked,reconnecting,restored)
        self.standby=dict(self.current,**result,syncRepWaiters=waiters,
            disconnectedSeconds=reconnecting-blocked,attempted=len(orders),
            acknowledged=sum(bool(r.get("ack")) for r in orders),committed=len(actual),
            inventory=True,replicaDigests=2,reconciled=True)
        self.current=None
        print("standby loss reconciled",json.dumps(self.standby),flush=True)

    def finish(self,state,restored):
        start=self.injected
        self.injected=None
        self.close()
        rows=list(self.rows.values())
        # Bucket completions by their observed end time, excluding warm-up and drain.
        window=metrics([r for r in rows if start<=r["end"]<restored],restored-start)
        resources=fault_resources(self.initial,self.final,self.peaks,window)
        resources.update(sampleLeadSeconds=round(start-self.sample_start,3),
                         sampleTailSeconds=round(self.overhang,3))
        self.current.update(window=metrics(rows),faultWindow=window,resources=resources,requests=len(rows))
        writer=state["primary"]
        require(writer!=self.before and state.get("fenceUID") and self.times["elect"]<=self.times["promote"],
                "missing fence or writer change")
        orders,actual=self.settle(state,start,restored)
        resumed=min(r["end"] for r in orders if r["start"]>=self.times["promote"] and r["readback"])
        require(any(start<r["start"]<self.times["promote"] for r in orders) and
                any(r["start"]>resumed and r["readback"] for r in orders),"no continuous orders across takeover")
        uncertain=[r for r in orders if not r.get("ack")]
        elapsed=lambda t:round(t-start,3)
        report=dict(self.current,reconciled=True,attempted=len(orders),
            acknowledged=len(orders)-len(uncertain),unconfirmedCommitted=sum(r["oid"] in actual for r in uncertain),
            unconfirmedAbsent=sum(r["oid"] not in actual for r in uncertain),
            orderResponses=dict(Counter(r["status"] for r in orders)),responses=dict(Counter(r["status"] for r in rows)),
            seconds=dict(isolated=elapsed(self.times["elect"]),promotionStarted=elapsed(self.times["promote"]),
                         promoted=elapsed(self.times.get("replicate") or self.times["rebuild"]),
                         commitReadback=elapsed(resumed),twoStandbys=elapsed(restored)),
            under20s=resumed-start<20,inventory=True,cumulativeOrders=len(actual),replicaDigests=2)
        self.rounds.append(report)
        self.current=None
        print("commerce verified",json.dumps(report),flush=True)


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output",required=True,type=Path)
    parser.add_argument("--bind-images",action="store_true")
    parser.add_argument("--rounds",type=int,choices=(2,4,6),default=2,help="Alternate stop and business network isolation")
    opts=parser.parse_args()
    with opts.output.open("x") as out:
        def run(call,args,journal):
            require(args.name=="shop" and args.namespace=="lab" and args.database_node.startswith("sbi-v3-"),"lab only")
            traffic=Traffic(call,args,opts.output)
            try:
                core_pg.sql(call,"shop-pg","supabase_admin",v3_capacity.SEED)
                v3_ha_smoke.verify(call,args,journal,False,rounds=opts.rounds,traffic=traffic)
                require(traffic.standby and len(traffic.rounds)==opts.rounds,"missing fault")
            except Exception as exc:
                json.dump(dict(scope="local-k3s",status="failed",standbyLoss=traffic.standby,rounds=traffic.rounds,
                               current=traffic.current,error=type(exc).__name__),out,indent=2)
                out.flush()
                raise
            passed=all(r["under20s"] for r in traffic.rounds)
            json.dump(dict(scope="local-k3s",status="passed" if passed else "failed",
                           standbyLoss=traffic.standby,transactionChecks="passed",
                           takeoverTimeTarget="passed" if passed else "missed",rounds=traffic.rounds),out,indent=2)
            out.write("\n")
            out.flush()
            require(passed,"business takeover missed the 20-second target")
        v3_smoke.run(run,meter_worker=True,bind_images=opts.bind_images)


if __name__=="__main__":
    main()
