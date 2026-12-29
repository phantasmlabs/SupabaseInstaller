"""Closed-loop commerce workload for disposable V3 labs only."""
from contextlib import closing
import hashlib
import ipaddress
import json
import re
import sqlite3
import uuid

import core_pg
from compute import require

# Deliberately do not source P6's destructive seeder or replace auth.uid().
SEED = """
BEGIN;
CREATE TABLE public.p5_products(id int PRIMARY KEY,category int NOT NULL,name text NOT NULL,
 price int NOT NULL,stock int NOT NULL CHECK(stock>=0),description text NOT NULL);
CREATE INDEX ON public.p5_products(category,id);
CREATE TABLE public.p5_orders(id uuid PRIMARY KEY,customer uuid NOT NULL,
 product int NOT NULL REFERENCES public.p5_products(id),amount int NOT NULL,
 placed_at timestamptz NOT NULL DEFAULT now(),fixture boolean NOT NULL DEFAULT false);
CREATE INDEX ON public.p5_orders(customer,placed_at DESC);
ALTER TABLE public.p5_orders ENABLE ROW LEVEL SECURITY;
CREATE POLICY p5_own ON public.p5_orders FOR SELECT TO authenticated USING(customer=(SELECT auth.uid()));
REVOKE ALL ON public.p5_orders, public.p5_products FROM PUBLIC, anon, authenticated;
GRANT SELECT ON public.p5_orders, public.p5_products TO authenticated;
CREATE FUNCTION public.p5_buy(sku int,oid uuid) RETURNS uuid LANGUAGE plpgsql
 SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE buyer uuid := auth.uid(); cost int;
BEGIN
 IF buyer IS NULL THEN RAISE EXCEPTION 'unauthorized'; END IF;
 UPDATE public.p5_products SET stock=stock-1 WHERE id=sku AND stock>0 RETURNING price INTO STRICT cost;
 INSERT INTO public.p5_orders(id,customer,product,amount) VALUES (oid,buyer,sku,cost);
 RETURN oid;
END $$;
REVOKE ALL ON FUNCTION public.p5_buy(int,uuid) FROM PUBLIC,anon;
GRANT EXECUTE ON FUNCTION public.p5_buy(int,uuid) TO authenticated;
INSERT INTO public.p5_products SELECT i,i%100,'SKU-'||i,100+i%9900,100000,repeat(md5(i::text),6)
 FROM generate_series(1,50000)i;
INSERT INTO public.p5_orders SELECT md5('seed'||i)::uuid,md5('sbi-'||(i%1000))::uuid,
 1+i%50000,100+(1+i%50000)%9900,now()-i*interval '1 second',true FROM generate_series(1,100000)i;
ANALYZE public.p5_orders;
ANALYZE public.p5_products;
COMMIT;
"""

USERS = r"""
const {createHash,createHmac,randomUUID}=require('node:crypto')
const addr='http://'+process.argv[1]+':3000/'
const opts=JSON.parse(process.argv[2]||'{}')
const read=opts.reader?'http://'+opts.reader+':3000/':null
const b64=x=>Buffer.from(JSON.stringify(x)).toString('base64url')
const users=Array.from({length:1000},(_,i)=>{
 const sub=createHash('md5').update('sbi-'+i).digest('hex')
   .replace(/^(.{8})(.{4})(.{4})(.{4})(.+)$/,'$1-$2-$3-$4-$5')
 const raw=b64({alg:'HS256',typ:'JWT'})+'.'+b64({sub,role:'authenticated',exp:Math.floor(Date.now()/1000)+120+3*(opts.seconds||0)})
 const sig=createHmac('sha256',process.env.AUTH_JWT_SECRET).update(raw).digest('base64url')
 return {sub,headers:{authorization:'Bearer '+raw+'.'+sig,'content-type':'application/json'}}
})
"""

READY=USERS+"""
async function ready(){
  for(let attempt=0;attempt<12;attempt++){
    try{
      const response=await fetch(addr+'p5_products?id=eq.1&select=id',
         {headers:users[0].headers,signal:AbortSignal.timeout(1500)})
      if(response.ok && (await response.json())[0]?.id===1)return console.log('true')
    }catch{}
    await new Promise(done=>setTimeout(done,250))
  }
  process.exit(1)
}
ready()
"""

CLIENT = USERS + r"""
const writes=[]
const ledger=[]
const round=x=>+x.toFixed(2)
// Count at report precision. Retain neither millions of latency samples nor
// per-batch percentiles (which cannot be averaged into a stage percentile).
function histogram(){
 const bins=new Map()
 let count=0, keys
 return {
   get length(){return count},
   push(ms){
     const key=round(ms)
     bins.set(key,(bins.get(key)||0)+1)
     count++
   },
   pct(p){
     if(!count)return null
     keys??=Array.from(bins.keys()).sort((a,b)=>a-b)
     let rank=Math.ceil(count*p/100)
     for(const key of keys)if((rank-=bins.get(key))<=0)return key
   }
 }
}
async function stage(n) {
 const sources={primary:0,replica:0}, readerHits={}
 const repetitions=opts.rounds?.[n]
 let rounds=0
 const success=[0,0,0], errors={}
 const start=performance.now()
 const window=opts.fixedWindow?opts.seconds*1000:0
 const samples=histogram(),byKind=[histogram(),histogram(),histogram()]
 let completed=0,timeouts=0,requests=0
 do {
 await Promise.all(Array.from({length:n},async (_,worker)=>{
  for(let i=0;i<20;i++){
   const j=(rounds*n+worker)*20+i+n*997, v=(worker+i)%10
   const {sub,headers}=users[j%1000], sku=1+(j*7919)%50000
   const kind=v<5?0:v<8?1:2
   const oid=kind===2?randomUUID():null
   const path=['p5_products?category=eq.'+sku%100+'&order=id&limit=12&offset='+(j%40)*12,
       'p5_orders?order=placed_at.desc&limit=10','rpc/p5_buy'][kind]
   const t=performance.now()
   let failure='transport'
   let status='ok'
   try {
    const res=await fetch((kind===0&&read?read:addr)+path,{headers,method:oid?'POST':'GET',
         body:oid?JSON.stringify({sku,oid}):undefined,signal:AbortSignal.timeout(3500)})
    failure=res.ok?'invalid_payload':String(res.status)
    const rows=await res.json()
    if(!res.ok || (kind===0 && !(rows.length===12 && rows.every(r=>r.category===sku%100))) ||
       (kind===1 && !(rows.length===10 && rows.every(r=>r.customer===sub))) ||
       (kind===2 && rows!==oid)) throw Error()
    if(kind===0){
     const source=read?res.headers.get('x-sbi-read-source'):'primary'
     if(source==='primary')sources.primary++
     else if(/^shop-ro-[1-5]$/.test(source)){
       sources.replica++
       readerHits[source]=(readerHits[source]||0)+1
     }
     else throw Error('unknown catalog source')
    }
    if(oid && !opts.stream) writes.push([oid,sub,sku,100+sku%9900].join(':'))
    success[kind]++
   } catch (error) {
     if(error.name==='TimeoutError'){failure='timeout';timeouts++}
     status=failure
     errors[failure]=(errors[failure]||0)+1
   }
   const done=performance.now()
   if(!window || done-start<=window){
     samples.push(done-t)
     if(status==='ok')completed++
     if(opts.diagnose)byKind[kind].push(done-t)
   }
   if(opts.ledger)ledger.push([rounds,worker,i,oid,status])
   requests++
  }
 }))
 if(opts.stream){
   const line=JSON.stringify({table:opts.stream,round:rounds,requests:ledger})+'\n'
   if(!process.stdout.write(line))await require('node:events').once(process.stdout,'drain')
   ledger.length=0
 }
 rounds++
 if(!opts.stream && requests>1000000)throw Error('use streaming for long stages')
 } while(repetitions?rounds<repetitions:performance.now()-start<(opts.seconds||0)*1000)
 const seconds=(performance.now()-start)/1000
 const q=samples.pct
 const ok=success.reduce((a,b)=>a+b,0)
 const requestLatency=opts.diagnose?Object.fromEntries(byKind.map((values,i)=>{
   const pct=values.pct
   return [['catalog','history','buy'][i],{samples:values.length,p50_ms:pct(50),p95_ms:pct(95),p99_ms:pct(99)}]
 })):undefined
 return {requestLatency,concurrency:n,rounds,sources,readerHits,requests,success:ok,failed:requests-ok,errors,
     failure_pct:round(100*(1-ok/requests)),seconds:round(seconds),timeouts,
     measuredSeconds:window?opts.seconds:round(seconds),measuredSuccess:window?completed:ok,
     rps:round(window?completed/opts.seconds:ok/seconds),
     p50_ms:q(50),p95_ms:q(95),p99_ms:q(99),catalog:success[0],history:success[1],orders:success[2]}
}
async function main(){
 const stages=[]
 for(const n of (opts.stages||[12,48,96])) stages.push(await stage(n))
 if(opts.stream)return console.log(JSON.stringify({table:opts.stream,stages}))
 const digest=createHash('sha256').update(writes.sort().join(',')).digest('hex')
 console.log(JSON.stringify({stages,digest,ledger:opts.ledger?ledger:undefined}))
}
main().catch(()=>process.exit(1))
"""

AUDIT = """
WITH fresh AS (SELECT * FROM public.p5_orders WHERE NOT fixture),
sold AS (SELECT product,count(*) AS n FROM fresh GROUP BY product)
SELECT json_build_object('orders',count(*),
 'digest',encode(sha256(convert_to(string_agg(id::text||':'||customer||':'||product||':'||amount,
   ',' ORDER BY id),'UTF8')),'hex'),
 'inventory',(SELECT count(*)=50000 AND bool_and(stock=100000-coalesce(n,0))
   FROM public.p5_products LEFT JOIN sold ON product=id),
 'history',(SELECT count(*) FROM public.p5_orders WHERE fixture))
FROM fresh
"""


def expected_receipt(users,n,index,worker,i,oid):
    require(str(uuid.UUID(oid))==oid,"invalid order id")
    j=(index*n+worker)*20+i+n*997
    sku=1+(j*7919)%50000
    return f"{oid}:{users[j%1000]}:{sku}:{100+sku%9900}"


def receipt_digest(receipts):
    digest=hashlib.sha256()
    for index,(receipt,) in enumerate(receipts):
        if index:
            digest.update(b",")
        digest.update(receipt.encode())
    return digest.hexdigest()


def reconcile_failure(sql,prefix,batches):
    """Resolve lost responses on the original writer. Never replay a POST."""
    require(re.fullmatch(r"p5[a-z0-9_]*_",prefix) is not None,"unexpected order table")
    users=[str(uuid.UUID(hashlib.md5(f"sbi-{i}".encode()).hexdigest())) for i in range(1000)]
    with closing(sqlite3.connect("")) as sales:
        sales.execute("CREATE TABLE sales(id TEXT PRIMARY KEY, receipt TEXT, ack INTEGER, present INTEGER) WITHOUT ROWID")
        total=0
        for n,rows in batches:
            require(n in (12,48,96),"unexpected concurrency")
            require(len(rows)==20*n and type(rows[0][0]) is int,"incomplete failure ledger")
            seen=set()
            for index,worker,i,oid,status in rows:
                require(type(index) is int and index==rows[0][0] and index>=0 and type(worker) is int and type(i) is int
                        and 0<=worker<n and 0<=i<20 and (worker,i) not in seen
                        and isinstance(status,str) and status and (oid is not None)==((worker+i)%10>=8),
                        "invalid order position")
                seen.add((worker,i))
                if oid is None:
                    continue
                receipt=expected_receipt(users,n,index,worker,i,oid)
                sales.execute("INSERT INTO sales VALUES (?,?,?,?)",(oid,receipt,status=="ok",status=="ok"))
                total+=1
        require(total>0,"no orders in ledger")
        # Only canonical UUIDs and the validated fixture prefix reach SQL.
        # Bound each query even if an entire long stage timed out.
        cursor=""
        while True:
            keys=[row[0] for row in sales.execute(
                "SELECT id FROM sales WHERE NOT ack AND id>? ORDER BY id LIMIT 500",(cursor,))]
            if not keys:
                break
            cursor=keys[-1]
            literals=",".join(f"'{key}'" for key in keys)
            found=json.loads(sql(f"""SELECT coalesce(json_agg(id),'[]') FROM public.{prefix}orders
                WHERE NOT fixture AND id IN ({literals})"""))
            require(isinstance(found,list) and len(found)==len(set(found)) and set(found)<=set(keys),
                    "unexpected order lookup")
            sales.executemany("UPDATE sales SET present=1 WHERE id=?",((key,) for key in found))
        # Recheck the entire settlement, not just existence of the uncertain keys.
        # Absent means not visible at this audit, never permission to retry.
        audit=json.loads(sql("SET statement_timeout='120s';\n"+AUDIT.replace("p5_",prefix)))
        count,ack=sales.execute("SELECT count(*),coalesce(sum(ack),0) FROM sales WHERE present").fetchone()
        digest=receipt_digest(sales.execute("SELECT receipt FROM sales WHERE present ORDER BY id")) if count else None
        require(audit["inventory"] is True and audit["history"]==100000 and
                audit["orders"]==count and audit["digest"]==digest,"settlement mismatch")
        uncertain={key:bool(present) for key,present in sales.execute("SELECT id,present FROM sales WHERE NOT ack")}
        return dict(status="verified",acknowledged=ack,unconfirmedCommitted=count-ack,
                    unconfirmedAbsentAtCheck=len(uncertain)-(count-ack),committedById=uncertain)


def failure_batches(ledger,prefix,n):
    ledger.seek(0)
    rounds=0
    summary=None
    for line in ledger:
        batch=json.loads(line)
        if batch["table"]!=prefix:
            continue
        require(summary is None,"duplicate load summary")
        if "stages" in batch:
            summary,=batch["stages"]
            continue
        rows=batch["requests"]
        if "stage" in batch:
            summary=batch["stage"]
            require(not rounds and len(rows)%(20*n)==0,"incomplete load ledger")
        else:
            require(batch["round"]==rounds and len(rows)==20*n,"incomplete load round")
        for offset in range(0,len(rows),20*n):
            chunk=rows[offset:offset+20*n]
            require(all(row[0]==rounds for row in chunk),"wrong round")
            yield n,chunk
            rounds+=1
    require(rounds and summary and summary["concurrency"]==n and summary["rounds"]==rounds
            and summary["requests"]==rounds*20*n,"incomplete failure summary")


def streamed_result(lines, prefix, n, *, observation=None):
    """Reconstruct the expected sales from the durable, round-sized client log.

    Sort on disk after the measurement. The digest covers the same four fields
    as AUDIT, without buffering a full stage in the generator or on the host.
    """
    users=[str(uuid.UUID(hashlib.md5(f"sbi-{i}".encode()).hexdigest())) for i in range(1000)]
    with closing(sqlite3.connect("")) as sales:
        sales.execute("CREATE TABLE receipts(id TEXT PRIMARY KEY, receipt TEXT) WITHOUT ROWID")
        rounds=orders=0
        summary=None
        failed=False
        for line in lines:
            row=json.loads(line)
            require(summary is None and row["table"]==prefix,"unexpected stream record")
            if "stages" in row:
                summary,=row["stages"]
                if observation is not None:
                    observation["load"]=summary
                continue
            require(row["round"]==rounds and len(row["requests"])==20*n,"incomplete load round")
            seen=set()
            batch=[]
            for index,worker,i,oid,status in row["requests"]:
                require(index==rounds and 0<=worker<n and 0<=i<20 and (worker,i) not in seen,
                        "invalid request position")
                seen.add((worker,i))
                if status!="ok" or (oid is not None)!=((worker+i)%10>=8):
                    # Read through to the final latency/error histogram, never certify this stage.
                    failed=True
                    continue
                if oid is not None:
                    batch.append((oid,expected_receipt(users,n,index,worker,i,oid)))
            sales.executemany("INSERT INTO receipts VALUES (?,?)",batch)
            orders+=len(batch)
            rounds+=1
        require(not failed,"failed or misrouted request")
        require(summary and summary["concurrency"]==n and summary["rounds"]==rounds
                and summary["orders"]==orders and summary["requests"]==20*n*rounds,
                "incomplete load summary")
        digest=receipt_digest(sales.execute("SELECT receipt FROM receipts ORDER BY id"))
        return dict(stages=[summary],digest=digest)



def check(result,audit,*,comparison=False,stage=None):
    stages=result["stages"]
    expected=[12,48,96]
    if stage is not None:
        require(comparison and stage in expected,"invalid comparison stage")
        expected=[stage]
    require([s["concurrency"] for s in stages]==expected,"missing load stages")
    for s in stages:
        rounds=s["rounds"] if comparison else 1
        require(type(rounds) is int and rounds>0,"invalid rounds")
        require(s["requests"]==20*rounds*s["concurrency"]==s["success"]+s["failed"]
                and s["success"]==s["catalog"]+s["history"]+s["orders"]
                and not s["failed"],"failed commerce request: "+json.dumps(s))
        if comparison:
            if "readerHits" in s:
                hits=s["readerHits"]
                require(set(hits)<={f"shop-ro-{i}" for i in range(1,6)}
                        and all(type(v) is int and v>0 for v in hits.values())
                        and sum(hits.values())==s["sources"]["replica"],"incorrect reader totals")
            require([s["catalog"],s["history"],s["orders"]]==[rounds*s["concurrency"]*k for k in (10,6,4)]
                    and set(s["sources"])=={"primary","replica"}
                    and all(type(v) is int and v>=0 for v in s["sources"].values())
                    and sum(s["sources"].values())==s["catalog"],"workload mix or source mismatch")
    require(audit["inventory"] and audit["history"]==100000 and audit["digest"]==result["digest"]
            and audit["orders"]==sum(s["orders"] for s in stages),
            "commerce writes or inventory mismatch")
    return dict(stages=stages,verified_orders=audit["orders"],inventory=True)


def run(call,record,*,observation=None,ledger=None):
    require(record["name"]=="shop" and record["namespace"]=="lab","disposable shop lab only")
    name=record["database"]["failover"]["primary"]
    ref="deployment/shop-rest"
    ip=ipaddress.IPv4Address(json.loads(call("get","service/shop-rest","-o","json"))["spec"]["clusterIP"])
    require(ip.is_private,"private REST required")
    core_pg.sql(call,name,"supabase_admin",SEED)
    call("rollout","restart",ref)
    call("rollout","status",ref,"--timeout=45s",timeout=50)
    def client(program,options):
        return json.loads(call("exec","deployment/shop-storage","-c","storage","--","node","-e",
                               program,str(ip),json.dumps(options),timeout=35))
    require(client(READY,{}) is True,"load node cannot read the fixture")
    result=client(CLIENT,dict(ledger=True))
    if observation is not None:
        observation["stages"]=result["stages"]
    def sql(query):
        return core_pg.sql(call,name,"supabase_admin",query)
    batches=[]
    offset=0
    for stage in result["stages"]:
        end=offset+stage["requests"]
        rows=result["ledger"][offset:end]
        batches.append((stage["concurrency"],rows))
        if ledger is not None:
            ledger.write(json.dumps(dict(table="p5_",stage=stage,requests=rows))+"\n")
            ledger.flush()
        offset=end
    require(offset==len(result["ledger"]),"unexpected burst ledger length")
    if any(s["failed"] for s in result["stages"]):
        try:
            settlement=reconcile_failure(sql,"p5_",batches)
        except Exception as exc:
            settlement=dict(status="unresolved",error=type(exc).__name__)
        if observation is not None:
            observation["settlement"]=settlement
        else:
            print("failed burst settlement",json.dumps(settlement),flush=True)
        # check rejects the failed stage before inspecting the audit.
        return check(result,{})
    return check(result,json.loads(sql(AUDIT)))
