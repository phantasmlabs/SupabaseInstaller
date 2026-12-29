"""Exercise a sealed V3 transfer, isolated WAL replay and order recovery between disposable sites."""
import argparse
import base64
from contextlib import closing, contextmanager
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
from compute import require
import core_apps_smoke
import core_pg
import elastic_pg
import v3
import v3_archive
import v3_apps
import v3_capacity
import v3_recovery
import v3_smoke
import v3_restore
import v3_joint
import v3_joint_assets
import v3_joint_edge_smoke
import workloads


# Both sites use fresh, independent S3 credentials. Move bytes under their original
# versioned Storage keys, not via a second upload that would replace the DB rows.
PROBE = r"""
const {hosts,session,copy}=JSON.parse(require('fs').readFileSync(0,'utf8'))
const S=require('@aws-sdk/client-s3')
const {createHash,randomUUID}=require('crypto')
const assert=require('node:assert/strict')
const env=process.env,Bucket=env.GLOBAL_S3_BUCKET
let step='objects'
async function run(){
 const s3=new S.S3Client({endpoint:env.GLOBAL_S3_ENDPOINT,region:env.REGION,forcePathStyle:true})
 const send=cmd=>s3.send(cmd)
 if(copy){
   await send(new S.CreateBucketCommand({Bucket}))
   for(const obj of copy){
     await send(new S.PutObjectCommand({Bucket,Key:obj.key,Body:Buffer.from(obj.bytes,'base64'),
          ContentType:obj.type,Metadata:obj.metadata,CacheControl:obj.cache}))
   }
 }
 const listing=await send(new S.ListObjectsV2Command({Bucket}))
 assert(!listing.IsTruncated && listing.KeyCount>0)
 const objects=[]
 for(const {Key} of listing.Contents){
   const o=await send(new S.GetObjectCommand({Bucket,Key}))
   const b=Buffer.from(await o.Body.transformToByteArray())
   objects.push({key:Key,type:o.ContentType,metadata:o.Metadata,cache:o.CacheControl,
     bytes:b.toString('base64'),sha256:createHash('sha256').update(b).digest('hex')})
 }
 if(copy)assert.deepEqual(JSON.parse(JSON.stringify(objects)),copy)
 s3.destroy()
 step='orders'
 const url='http://'+hosts.rest+':3000/'
 async function query(path,body,token=session.access){
   const res=await fetch(url+path,{method:body?'POST':'GET',body:body&&JSON.stringify(body),
     headers:{Authorization:'Bearer '+token,'Content-Type':'application/json'},signal:AbortSignal.timeout(10000)})
   assert(res.ok)
   return res.json()
 }
 const before=await query('p5_orders?order=placed_at')
 assert.deepEqual(before.map(x=>x.id),copy?session.orders:[])
 const oid=randomUUID()
 assert.equal(await query('rpc/p5_buy',{sku:123,oid}),oid)
 const after=await query('p5_orders?order=placed_at')
 assert.deepEqual(after.map(x=>x.id),[...before.map(x=>x.id),oid])
 assert(after.every(x=>x.customer===session.id && x.product===123 && x.amount===223))
 step='unsigned function'
 const urlFn='http://'+hosts.functions+':9000/invoice'
 assert.equal((await fetch(urlFn,{signal:AbortSignal.timeout(5000)})).status,401)
 step='signed function'
 const signed=await fetch(urlFn,{headers:{Authorization:'Bearer '+env.ANON_KEY},signal:AbortSignal.timeout(30000)})
 step+=String(signed.status)
 assert(signed.ok && (await signed.text())==='invoice-v1')
 // A cold tenant can accept a WebSocket before its database connection is
 // ready. Include the first join and actual delivery in the recovery clock.
 step='realtime heartbeat'
 const WS=require('ws'),topic='realtime:orders'
 const started=Date.now()
 let joinMs,attempts=0
 const join=()=>new Promise((resolve,reject)=>{
   attempts++
   step='realtime heartbeat'
   const ws=new WS('ws://'+hosts.realtime+':4000/socket/websocket?vsn=1.0.0&apikey='+env.ANON_KEY,
      {headers:{Host:'realtime-dev.supabase-realtime:4000'},handshakeTimeout:5000})
   const timer=setTimeout(()=>{ws.terminate();reject(Error())},30000)
   const send=(event,ref,payload)=>ws.send(JSON.stringify({topic,event,ref,join_ref:'1',payload}))
   ws.once('error',reject)
   ws.once('close',()=>{clearTimeout(timer);reject(Error())})
   ws.once('open',()=>ws.send(JSON.stringify({topic:'phoenix',event:'heartbeat',ref:'0',payload:{}})))
   ws.on('message',data=>{
     const msg=JSON.parse(data)
     if(msg.event==='phx_reply' && msg.payload.status!=='ok')return ws.terminate()
     if(msg.event==='phx_reply' && msg.ref==='0'){
       step='realtime join'
       send('phx_join','1',{access_token:session.access,
         config:{private:false,broadcast:{ack:true,self:true},presence:{key:''},postgres_changes:[]}})
     }else if(msg.topic===topic && msg.event==='phx_reply' && msg.ref==='1'){
       joinMs=Date.now()-started
       step='realtime broadcast'
       send('broadcast','2',{type:'broadcast',event:'order',payload:{oid}})
     }else if(msg.topic===topic && msg.event==='broadcast' && msg.payload.payload.oid===oid && joinMs!=null){
       clearTimeout(timer)
       resolve()
       ws.terminate()
     }
   })
 })
 for(;;){
   try{await join();break}catch(e){
     // Only connect again before sending. A newly started tenant can still
     // close the socket. Include this delay, never replay a broadcast or buy.
     if(joinMs!=null || attempts>=6 || Date.now()-started>=60000)throw e
     await new Promise(resolve=>setTimeout(resolve,1500))
   }
 }
 console.log(JSON.stringify({objects,oid,joinMs,attempts}))
}
run().catch(()=>{console.log(JSON.stringify({failed:step}))})
"""


def probe(call,session,copy=None):
    # TCP readiness can precede tenant initialization on a restored database.
    v3_apps.wait_tenant(call,"shop",consecutive=3)
    hosts={role:json.loads(call("get","service/shop-"+role,"-o","json"))["spec"]["clusterIP"]
           for role in ("functions","rest","realtime")}
    result=json.loads(call("exec","-i","deployment/shop-storage","-c","storage","--","node","-e",PROBE,
                           body=json.dumps(dict(hosts=hosts,session=session,copy=copy)).encode()))
    require("failed" not in result,"site probe failed at "+result.get("failed",""))
    return result


def sql(call,query):
    return core_pg.sql(call,"shop-pg","supabase_admin",query)


def lab_only(args,db):
    require(args.name=="shop" and args.namespace=="lab" and db==args.database_node and
            re.fullmatch(r"sbi-v3-[a-f0-9]{8}-db",db),"disposable site required")


# pg_basebackup -X stream includes WAL through the end of the full backup.
# Never promote a PITR pod or copy the source cluster journal into the new site.
UNPACK = r"""
set -eu
umask 077
cd /store
test "$(cat owner)" = "$OWNER"
test -f first
test ! -e data
mkdir incoming
tar -xzf base.tar.gz -C incoming
test "$(cat incoming/PG_VERSION)" = 17
test "$(sha256sum incoming/backup_manifest | cut -d' ' -f1)" = "$MANIFEST"
test "$(LC_ALL=C pg_controldata incoming | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
pg_verifybackup --exit-on-error incoming >/dev/null
test ! -e incoming/standby.signal
test ! -e incoming/recovery.signal
test ! -L incoming/postgresql.auto.conf
: >incoming/postgresql.auto.conf
mv incoming data
"""


def rebuild(call,args,db,path,original,keys,base,meta):
    lab_only(args,db)
    require(args.authorize_cluster!=original and not path.exists(),"target must be a new cluster")
    call("create","namespace","lab")
    single=argparse.Namespace(**dict(vars(args),single=True,application_node=db,replica_node=[],reader_node=[],read_policy=None))
    identity=v3.plan(call,single)
    owner=secrets.token_hex(16)
    store=elastic_pg.ROOT/owner
    v3.prepare(call,"shop-pg-init",owner,store,db)
    pod="shop-import"
    spec=dict(restartPolicy="Never",nodeName=db,automountServiceAccountToken=False,
        volumes=[dict(name="data",hostPath=dict(path=str(store),type="Directory"))],
        containers=[dict(name="import",image=elastic_pg.IMAGE,imagePullPolicy="Never",command=["sleep","600"],
            securityContext=dict(runAsUser=100,runAsGroup=101,allowPrivilegeEscalation=False,capabilities={"drop":["ALL"]}),
            env=[dict(name=k,value=v) for k,v in dict(OWNER=owner,MANIFEST=meta["sha256"],SYSTEM_ID=meta["system"]).items()],
            volumeMounts=[dict(name="data",mountPath="/store")])])
    v3.create(call,"Pod",pod,owner,spec=spec)
    call("wait","pod/"+pod,"--for=condition=Ready","--timeout=60s")
    v3_archive.upload(call,pod,base,"/store/base.tar.gz")
    call("exec","pod/"+pod,"--","sh","-ec",UNPACK,timeout=180)
    call("delete","pod/"+pod,"--grace-period=1","--wait=true")
    v3.create(call,"Secret","shop-pg-keys",owner,immutable=True,data=keys)
    with checkpoint.locked(path) as journal:
        journal.write(dict(operation=owner,identity=identity,name="shop",namespace="lab",prepared=True))
        v3.install(call,single,journal,lab_aliases=True)


def manager_backup(call,manager,root,state,keys,master,control):
    # The same disposable Manager fixture as v3_joint_smoke. Never open an
    # operator's database or reuse the source operation on the target.
    with tempfile.TemporaryDirectory(dir="/tmp") as d:
        tmp=Path(d).resolve()
        token=base64.b64decode(keys["service"],validate=True)
        (tmp/"token").write_bytes(token)
        (tmp/"master").write_bytes(master)
        binding=dict(cluster=state["identity"]["cluster"],operation=state["operation"],
                     name="shop",namespace="lab",tokenFile=str(tmp/"token"),
                     api="https://api.example.test",site="https://site.example.test",
                     authIP=json.loads(call("get","service/shop-auth","-o","json"))["spec"]["clusterIP"])
        (tmp/"binding").write_text(json.dumps(binding))
        subprocess.run(["go","test","./apps/manager/cmd/manager","-run","^TestJointLabManager$","-count=1"],
                       cwd=Path(__file__).resolve().parents[2],env=dict(os.environ,SBI_JOINT_LAB=str(tmp)),check=True)
        fingerprint=v3_joint_assets.binding(binding,state,token)
        v3_joint_assets.manager(manager,"backup-control-plane",control,root/"manager.enc",db=tmp/"manager.db")
        return dict(binding=dict(operation=state["operation"]),fingerprint=fingerprint)


def unpack_site(manager,root,archive,pin,keys):
    key,control,master=v3_joint_assets.keys(keys)
    doc=v3_joint.decode(argparse.Namespace(manager=manager,bundle=archive,sha256=pin),root,key)
    require(doc.get("exercise")=="shop-site","unexpected archive purpose")
    item=doc["item"]
    data=v3_joint_assets.open_inputs(manager,root,control,item)
    state=data["sourceState"]
    require(data["cluster"]==state["identity"]["cluster"]==item["identity"]["cluster"]
            and state["name"]=="shop" and state["namespace"]=="lab"
            and data["manager"]["binding"]["operation"]==state["operation"]
            and v3_recovery.catalog(root,state,item["ref"])==item,"unexpected source binding")
    expected={str(f.relative_to(root)) for f in v3_joint.files(root,item)}
    require(set(doc["files"])==expected|{"credentials.enc","manager.enc"},"unexpected transfer inventory")
    require(v3_recovery.utc(item["start"])<v3_recovery.utc(doc["target"])<v3_recovery.utc(item["end"]),
            "unsealed recovery point")
    v3_joint_assets.isolated(manager,root,data["manager"],control,master)
    return data,item,doc["target"]


def validate_receipts(rows,session):
    ids=session["orders"]
    require(len(ids)==len(set(ids))==2 and len(rows)==2,"expected two distinct receipts")
    for row,oid in zip(rows,ids):
        require(row["id"]==oid==str(uuid.UUID(oid)) and row["customer"]==session["id"]==str(uuid.UUID(session["id"]))
                and row["product"]==123 and row["amount"]==223 and row["fixture"] is False
                and re.fullmatch(r"[0-9T:.+-]{19,35}",row["placed_at"]),"unexpected order in replay")


RECEIPTS="""SELECT json_agg(o ORDER BY placed_at) FROM public.p5_orders o WHERE NOT fixture"""


def replay_orders(call,args,record,root,item,target,data):
    # Separate, read-only WAL validation. Never attach the restored data
    # directory to the serving deployment or change the production PITR binding.
    lab_only(args,args.database_node)
    require(record["identity"]["cluster"]==args.authorize_cluster!=data["cluster"]
            and record["operation"]!=data["sourceState"]["operation"],"not an independent target")
    v3_restore._cluster(call,record)
    folder=v3_recovery.directory(root,item["ref"])
    meta=item["meta"]
    files=v3_joint.files(root,item)
    manifest=v3_restore._manifest(record,meta,target,args.database_node,"site")
    pod=manifest["metadata"]["name"]
    uid=json.loads(call("create","-f","-","-o","json",body=json.dumps(manifest).encode()))["metadata"]["uid"]
    def guard():
        obj=v3_restore._pod(call,record,pod)
        require(obj and obj["metadata"]["uid"]==uid and obj["status"]["phase"]=="Running"
                and not obj["metadata"].get("deletionTimestamp"),"lost replay Pod")
    def query(statement):
        guard()
        return call("exec","-i",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin",
                    "-d","postgres","-v","ON_ERROR_STOP=1",body=statement.encode(),timeout=15).decode().strip()
    try:
        inputs=[(f,"/work/"+str(f.relative_to(folder))) for f in files if f.name=="base.tar.gz" or f.parent.name=="wal"]
        v3_restore._load(call,pod,inputs,guard,meta)
        secret=dict(immutable=True,metadata=data["sourceKeys"],data=data["keys"])
        proof=v3_recovery.identity_sql(data["sourceState"],secret,meta["system"],restoring=True)
        require(query(proof)=="t" and query("SELECT to_regclass('public.source_only') IS NULL")=="t",
                "replay crossed time or identity boundary")
        rows=json.loads(query(RECEIPTS))
        validate_receipts(rows,data["session"])
        require(json.loads(query(v3_capacity.AUDIT))==data["audit"],"replay inventory mismatch")
        return rows
    finally:
        v3_restore.cleanup(call,record,pod,expected_uid=uid)


def backfill(call,rows,data):
    # Only the disposable fixture's single post-base transaction is authorized.
    # Lock the destination, compare its exact starting state, then restore the
    # original row and stock delta atomically. Do not replay the purchase RPC.
    validate_receipts(rows,data["session"])
    require(json.loads(sql(call,RECEIPTS))==rows[:1],"destination no longer at base")
    row=rows[1]
    sql(call,f"""BEGIN;
        LOCK TABLE public.p5_products, public.p5_orders IN EXCLUSIVE MODE;
        DO $body$ BEGIN
          IF (SELECT count(*) FROM public.p5_orders WHERE NOT fixture)<>1 OR
             NOT EXISTS (SELECT FROM public.p5_orders WHERE id='{rows[0]['id']}' AND NOT fixture)
          THEN RAISE EXCEPTION 'unexpected target transactions'; END IF;
          UPDATE public.p5_products SET stock=stock-1 WHERE id=123 AND stock=99999 AND price=223;
          IF NOT FOUND THEN RAISE EXCEPTION 'inventory changed'; END IF;
          INSERT INTO public.p5_orders(id,customer,product,amount,placed_at)
            VALUES ('{row['id']}','{row['customer']}',123,223,'{row['placed_at']}'::timestamptz);
        END $body$; COMMIT;""")
    require(json.loads(sql(call,RECEIPTS))==rows and json.loads(sql(call,v3_capacity.AUDIT))==data["audit"],
            "post-base receipt reconciliation failed")


@contextmanager
def https_entry(directory):
    """One loopback HTTPS entry for both labs. Forward only the two fixture requests."""
    from http.client import HTTPSConnection
    from http.server import BaseHTTPRequestHandler, HTTPServer
    import ssl
    import threading

    read="/p5_orders?order=placed_at"
    buy="/rpc/p5_buy"
    endpoint=None
    # A separate client container in the selected site's network namespace
    # reaches its private REST Service. No host ports, tokens or remote URLs.
    forward="""
const {addr,path,auth,body}=JSON.parse(require('fs').readFileSync(0,'utf8'))
fetch('http://'+addr+':3000'+path,{method:body?'POST':'GET',body:body||undefined,
  headers:{authorization:auth,'content-type':'application/json'},signal:AbortSignal.timeout(8000)})
.then(async r=>{if(!r.ok)process.exit(1); console.log(JSON.stringify(await r.json()))})
.catch(()=>process.exit(1))
"""
    class Handler(BaseHTTPRequestHandler):
        def log_message(self,*args):
            pass

        def handle_request(self):
            route=endpoint
            if route is None:
                return self.send_error(503)
            node,addr,auth=route
            if not secrets.compare_digest(self.headers.get("Authorization",""),auth):
                return self.send_error(403)
            if (self.command,self.path) not in (("GET",read),("POST",buy)):
                return self.send_error(404)
            size=int(self.headers.get("Content-Length","0"))
            if not 0<=size<=128:
                return self.send_error(400)
            body=self.rfile.read(size).decode()
            payload=json.dumps(dict(addr=addr,path=self.path,auth=auth,body=body)).encode()
            response=subprocess.run(["docker","run","--rm","-i","--pull=never","--network","container:"+node,
                "--read-only","--cap-drop=ALL","--user","node","node:24-alpine","node","-e",forward],
                input=payload,capture_output=True,timeout=20)
            if response.returncode:
                return self.send_error(502)
            self.send_response(200)
            self.end_headers()
            self.wfile.write(response.stdout)

        do_GET=do_POST=handle_request

    key,cert=directory/"entry.key",directory/"entry.crt"
    subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=localhost",
                    "-addext","subjectAltName=IP:127.0.0.1","-keyout",str(key),"-out",str(cert)],
                   check=True,capture_output=True)
    server=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    server.load_cert_chain(cert,key)
    client=ssl.create_default_context(cafile=str(cert))
    with HTTPServer(("127.0.0.1",0),Handler) as http:
        http.socket=server.wrap_socket(http.socket,server_side=True)
        thread=threading.Thread(target=http.serve_forever,daemon=True)
        thread.start()
        def switch(call=None,args=None,session=None,*,purchase=False):
            nonlocal endpoint
            endpoint=None
            auth=""
            if call:
                lab_only(args,args.database_node)
                addr=json.loads(call("get","service/shop-rest","-o","json"))["spec"]["clusterIP"]
                auth="Bearer "+session["access"]
                endpoint=args.database_node,addr,auth
            def request(body=None):
                with closing(HTTPSConnection(*http.server_address,context=client,timeout=25)) as conn:
                    conn.request("POST" if body else "GET",buy if body else read,body,{"Authorization":auth})
                    response=conn.getresponse()
                    require(response.status==(200 if call else 503),"unexpected HTTPS site status")
                    if call:
                        return json.load(response)
            if not call:
                request()
                return
            def check():
                rows=request()
                require([r["id"] for r in rows]==session["orders"] and
                        all(r["customer"]==session["id"] and r["amount"]==223 and r["product"]==123 for r in rows),
                        "wrong site receipts")
            check()
            if purchase:
                oid=str(uuid.uuid4())
                require(request(json.dumps(dict(sku=123,oid=oid)))==oid,"cutover order unconfirmed")
                session["orders"].append(oid)
                check()
        try:
            yield switch
        finally:
            http.shutdown()
            thread.join()


def exercise(directory,bind):
    with https_entry(directory) as switch:
        return _exercise(directory,bind,switch)


def _exercise(directory,bind,switch):
    manager=Path(os.environ["SBI_JOINT_MANAGER"]).resolve(strict=True)
    escrow=directory/"escrow"
    escrow.mkdir(mode=0o700)
    keys=[escrow/k for k in ("archive","control","master")]
    for path in keys:
        path.write_bytes(base64.b64encode(secrets.token_bytes(32)))
    root=directory/"origin"
    root.mkdir(mode=0o700)
    fn=root/"source"/"invoice"
    fn.mkdir(parents=True)
    (fn/"index.ts").write_text(v3_joint_edge_smoke.INVOICE)
    bundle={}
    report=dict(scope="disposable-k3s-single-to-single",restoreMode="encrypted base, isolated WAL replay and audited order backfill")
    withdrawn=None
    def source(call,args,journal,join):
        nonlocal withdrawn
        lab_only(args,args.database_node)
        sql(call,v3_capacity.SEED)
        call("rollout","restart","deployment/shop-rest")
        call("rollout","status","deployment/shop-rest","--timeout=90s")
        session=core_apps_smoke.verify(call,"shop-storage",None)
        first=probe(call,session)
        report.update(sourceRealtimeJoinMs=first["joinMs"],sourceSocketAttempts=first["attempts"])
        session["orders"]=[first["oid"]]
        config=workloads.render("lab","shop","shop-api",fn.parent)["items"][0]
        files=json.loads(call("get","configmap/"+config["metadata"]["name"],"-o","json"))["data"]
        require(files==config["data"],"unexpected function source")
        pgkeys=json.loads(call("get","secret/shop-pg-keys","-o","json"))
        bundle.update(cluster=args.authorize_cluster,session=session,objects=first["objects"],
            keys=pgkeys["data"],files=files,
            storage=json.loads(call("get","secret/shop-s3","-o","json"))["data"]["AWS_ACCESS_KEY_ID"])
        r=v3_recovery.snapshot(journal.path)
        key,control,master=v3_joint_assets.keys(keys)
        with v3_recovery.lock(root):
            item=v3_recovery.create(call,r,root)
            report["baseEndLSN"]=item["meta"]["endLSN"]
            switch(call,args,session,purchase=True)
            report["lastOrderUTC"]=sql(call,v3_recovery.CLOCK.replace("clock_timestamp()","max(placed_at)")+
                                      " FROM public.p5_orders WHERE NOT fixture")
            bundle["audit"]=json.loads(sql(call,v3_capacity.AUDIT))
            require(bundle["audit"]["orders"]==2 and bundle["audit"]["inventory"],"source audit failed")
            cut=sql(call,v3_recovery.CLOCK)
            # Seal a later transaction as well. Recovery must stop before it.
            sql(call,"CREATE TABLE public.source_only(id int)")
            item=v3_recovery.seal(call,r,root,item["ref"])
            bundle.update(sourceState=r,sourceKeys=pgkeys["metadata"],
                          manager=manager_backup(call,manager,root,r,pgkeys["data"],master,control))
            v3_joint_assets.seal_inputs(manager,root,control,item,bundle)
            members={str(path.relative_to(root)):path for path in v3_joint.files(root,item)}
            members.update({name:root/name for name in ("credentials.enc","manager.enc")})
            cfg=argparse.Namespace(manager=manager,bundle=root/"export.enc")
            doc=dict(format=v3_joint.FORMAT,exercise="shop-site",item=item,target=cut)
            pin=v3_joint.encode(cfg,root,doc,members,key)
            (escrow/"pin").write_text(pin)
            bundle.clear()
        withdrawn=time.monotonic()
        switch()
        report.update(sourceStopUTC=sql(call,v3_recovery.CLOCK),sourceWithdrawn=True,
                      recoveryTargetUTC=cut,archiveEndUTC=item["end"],walSegments=item["archive"]["segments"])
        print("source confirmed, two orders and encrypted archive captured",flush=True)

    def install(call,args,db,path):
        item=point
        folder=v3_recovery.directory(root,item["ref"])
        v3_archive.verify(folder,item["meta"])
        rebuild(call,args,db,path,bundle["cluster"],bundle["keys"],folder/"base.tar.gz",item["meta"])

    def target(call,args,journal,join):
        require(json.loads(call("get","secret/shop-s3","-o","json"))["data"]["AWS_ACCESS_KEY_ID"]!=bundle["storage"],
                "source object credentials reused")
        require(json.loads(call("get","secret/shop-pg-keys","-o","json"))["data"]==bundle["keys"],"secret mismatch")
        require(sql(call,"SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery() "
                    "AND to_regclass('public.source_only') IS NULL")==point["meta"]["system"],"wrong database")
        require(v3_recovery.bind(bundle["sourceState"])==point["identity"],"source binding mismatch")
        original=v3_recovery.identity_sql(bundle["sourceState"],dict(immutable=True,metadata=bundle["sourceKeys"],
            data=bundle["keys"]),point["meta"]["system"])
        require(sql(call,original)=="t","archive signing identity mismatch")
        stage=time.monotonic()
        rows=replay_orders(call,args,journal.read(),root,point,cut,bundle)
        report.update(replaySeconds=round(time.monotonic()-stage,3),pausedReadOnly=True)
        stage=time.monotonic()
        backfill(call,rows,bundle)
        report.update(backfillSeconds=round(time.monotonic()-stage,3),backfilledOrders=1)
        restored_probe=probe(call,bundle["session"],bundle["objects"])
        report.update(targetRealtimeJoinMs=restored_probe["joinMs"],targetSocketAttempts=restored_probe["attempts"])
        core_apps_smoke.verify(call,"shop-storage",bundle["session"])
        bundle["session"]["orders"].append(restored_probe["oid"])
        require(v3_archive.verify(root/point["ref"],point["meta"])==point["archive"],"source archive changed")
        stage=time.monotonic()
        switch(call,args,bundle["session"],purchase=True)
        report.update(httpsCutoverSeconds=round(time.monotonic()-stage,3),sameHttpsEntry=True)
        stage=time.monotonic()
        audit=json.loads(sql(call,v3_capacity.AUDIT))
        require(audit["orders"]==4 and audit["inventory"] and audit["history"]==100000,"order audit failed")
        require([r["id"] for r in json.loads(sql(call,RECEIPTS))]==bundle["session"]["orders"],"unexpected final receipts")
        now=time.monotonic()
        report.update(reconciliationSeconds=round(now-stage,3),withdrawalToVerifiedSeconds=round(now-withdrawn,3),
             distinctClusters=True,distinctObjectCredentials=True,originalKeys=True,sourceCanaryAbsent=True,
             objectsVerified=len(bundle["objects"]),sessionRefresh=True,realtimeHeartbeat=True,realtimeBroadcast=True,signedFunction=True,
             verifiedOrders=4,inventory=True,confirmedOrdersLost=0,
             businessRecoverySeconds=round(now-started,3))
        # The source enrollment is bound to the old cluster. Only this newly
        # created lab, after verifying the old marker and restored keys, may
        # establish a separate backup chain. Never modify the old repository.
        lab_only(args,args.database_node)
        live=v3_recovery.source(call,journal.read())
        require(v3_recovery.bind(live)["cluster"]!=point["identity"]["cluster"],"source cluster")
        sql(call,"BEGIN; "+original.removesuffix(";")+
            "\n\\gset\n\\if :accepted\nALTER DATABASE postgres RESET sbi.v3_jwt_v1;\n"
            "\\else\nSELECT 1/0;\n\\endif\nCOMMIT;")
        repo=root/"target-backups"
        with v3_recovery.lock(repo):
            fresh=v3_recovery.create(call,journal.read(),repo)
            record=journal.read()
            pod,uid=v3_recovery.restore(call,record,repo,fresh["ref"],fresh["end"],args.database_node,with_uid=True)
            try:
                def restored(statement):
                    obj=v3_restore._pod(call,record,pod)
                    require(obj and obj["metadata"]["uid"]==uid,"replacement restore Pod")
                    result=call("exec","-i",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin",
                                "-d","postgres","-v","ON_ERROR_STOP=1",body=statement.encode(),timeout=15)
                    return json.loads(result)
                require(restored(v3_capacity.AUDIT)==audit and
                        [r["id"] for r in restored(RECEIPTS)]==bundle["session"]["orders"],"new backup mismatch")
                report.update(newBackupVerified=True,newBackupRestoredOrders=4)
            finally:
                v3_restore.cleanup(call,record,pod,expected_uid=uid)
        switch()
    v3_smoke.run(source,evolving=True,bind_images=bind,functions_dir=fn.parent)
    started=time.monotonic()
    dest=directory/"destination"
    dest.mkdir(mode=0o700)
    archive=dest/"received.enc"
    pin=(escrow/"pin").read_text()
    require(v3_archive._digest(root/"export.enc")==pin,"source transfer mismatch")
    with (root/"export.enc").open("rb") as src,archive.open("xb") as out:
        shutil.copyfileobj(src,out)
        out.flush()
        os.fsync(out.fileno())
    require(v3_archive._digest(archive)==pin,"remote copy mismatch")
    report.update(transferSeconds=round(time.monotonic()-started,3),encryptedBytes=archive.stat().st_size)
    # Only the encrypted transfer and independently held keys may survive.
    shutil.rmtree(directory/"origin")
    require(not root.exists() and not bundle,"source staging survived")
    root=dest
    print("source cluster and staging removed; verifying encrypted transfer",flush=True)
    bundle,point,cut=unpack_site(manager,root,archive,pin,keys)
    require(v3_recovery.utc(report["lastOrderUTC"])<=v3_recovery.utc(cut)<v3_recovery.utc(point["end"])
            <=v3_recovery.utc(report["sourceStopUTC"]),"order outside the recoverable interval")
    report.update(managerIsolated=True,sourceStagingRemoved=True)
    print("control-plane restore checked; provisioning independent target",flush=True)
    require(bundle["files"]["invoice.index.ts"]==v3_joint_edge_smoke.INVOICE,"unknown archived function")
    restored=root/"target"/"invoice"
    restored.mkdir(parents=True)
    (restored/"index.ts").write_text(bundle["files"]["invoice.index.ts"])
    require(bundle["files"]==workloads._sources(restored.parent),"function dispatcher mismatch")
    v3_smoke.run(target,evolving=True,install_single=install,bind_images=bind,functions_dir=restored.parent)
    return report


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bind-images",action="store_true")
    parser.add_argument("--output",type=Path,required=True)
    opts=parser.parse_args()
    os.umask(0o077)
    with opts.output.open("x") as out,tempfile.TemporaryDirectory() as folder:
        result=exercise(Path(folder).resolve(),opts.bind_images)
        json.dump(result,out,indent=2)
        out.write("\n")
        print(json.dumps(result),flush=True)
