"""Short, closed-loop P6-style workload for a disposable local V3 drill only."""
import ipaddress
import json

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

CLIENT = r"""
const {createHash,createHmac,randomUUID}=require('node:crypto')
const addr='http://'+process.argv[1]+':3000/'
const b64=x=>Buffer.from(JSON.stringify(x)).toString('base64url')
const users=Array.from({length:1000},(_,i)=>{
 const sub=createHash('md5').update('sbi-'+i).digest('hex')
   .replace(/^(.{8})(.{4})(.{4})(.{4})(.+)$/,'$1-$2-$3-$4-$5')
 const raw=b64({alg:'HS256',typ:'JWT'})+'.'+b64({sub,role:'authenticated',exp:Math.floor(Date.now()/1000)+120})
 const sig=createHmac('sha256',process.env.AUTH_JWT_SECRET).update(raw).digest('base64url')
 return {sub,headers:{authorization:'Bearer '+raw+'.'+sig,'content-type':'application/json'}}
})
const writes=[]
const round=x=>+x.toFixed(2)
async function stage(n) {
 const latency=[],success=[0,0,0], errors={}
 const start=performance.now()
 await Promise.all(Array.from({length:n},async (_,worker)=>{
  for(let i=0;i<20;i++){
   const j=worker*20+i+n*997, v=(worker+i)%10
   const {sub,headers}=users[j%1000], sku=1+(j*7919)%50000
   const kind=v<5?0:v<8?1:2
   const oid=kind===2?randomUUID():null
   const path=['p5_products?category=eq.'+sku%100+'&order=id&limit=12&offset='+(j%40)*12,
       'p5_orders?order=placed_at.desc&limit=10','rpc/p5_buy'][kind]
   const t=performance.now()
   let failure='transport'
   try {
    const res=await fetch(addr+path,{headers,method:oid?'POST':'GET',
         body:oid?JSON.stringify({sku,oid}):undefined,signal:AbortSignal.timeout(3500)})
    failure=res.ok?'invalid_payload':String(res.status)
    const rows=await res.json()
    if(!res.ok || (kind===0 && !(rows.length===12 && rows.every(r=>r.category===sku%100))) ||
       (kind===1 && !(rows.length===10 && rows.every(r=>r.customer===sub))) ||
       (kind===2 && rows!==oid)) throw Error()
    if(oid) writes.push([oid,sub,sku,100+sku%9900].join(':'))
    success[kind]++
   } catch { errors[failure]=(errors[failure]||0)+1 }
   latency.push(performance.now()-t)
  }
 }))
 const seconds=(performance.now()-start)/1000
 latency.sort((a,b)=>a-b)
 const q=p=>round(latency[Math.ceil(latency.length*p/100)-1])
 const ok=success.reduce((a,b)=>a+b,0)
 return {concurrency:n,requests:latency.length,success:ok,failed:latency.length-ok,errors,
     failure_pct:round(100*(1-ok/latency.length)),seconds:round(seconds),rps:round(ok/seconds),
     p50_ms:q(50),p95_ms:q(95),p99_ms:q(99),catalog:success[0],history:success[1],orders:success[2]}
}
async function main(){
 const stages=[]
 for(const n of [12,48,96]) stages.push(await stage(n))
 const digest=createHash('sha256').update(writes.sort().join(',')).digest('hex')
 console.log(JSON.stringify({stages,digest}))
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


def check(result,audit):
    stages=result["stages"]
    require([s["concurrency"] for s in stages]==[12,48,96],"missing load stages")
    for s in stages:
        require(s["requests"]==20*s["concurrency"]==s["success"]+s["failed"]
                and s["success"]==s["catalog"]+s["history"]+s["orders"]
                and not s["failed"],"failed commerce request: "+json.dumps(s))
    require(audit["inventory"] and audit["history"]==100000 and audit["digest"]==result["digest"]
            and audit["orders"]==sum(s["orders"] for s in stages)==624,
            "commerce writes or inventory mismatch")
    return dict(stages=stages,verified_orders=audit["orders"],inventory=True)


def run(call,record):
    require(record["name"]=="shop" and record["namespace"]=="lab","disposable shop lab only")
    name=record["database"]["failover"]["primary"]
    ref="deployment/shop-rest"
    ip=ipaddress.IPv4Address(json.loads(call("get","service/shop-rest","-o","json"))["spec"]["clusterIP"])
    require(ip.is_private,"private REST required")
    core_pg.sql(call,name,"supabase_admin",SEED)
    call("rollout","restart",ref)
    call("rollout","status",ref,"--timeout=45s",timeout=50)
    result=json.loads(call("exec","deployment/shop-storage","-c","storage","--","node","-e",
                           CLIENT,str(ip),timeout=35))
    return check(result,json.loads(core_pg.sql(call,name,"supabase_admin",AUDIT)))
