"""Two disposable V3 single sites. Carry only a physical backup, keys and object copies."""
import argparse
import json
import os
from pathlib import Path
import re
import secrets
import sys
import tempfile
import time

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
 assert.deepEqual(before.map(x=>x.id),copy?[session.order]:[])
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


def exercise(root,bind):
    manager=Path(os.environ["SBI_JOINT_MANAGER"]).resolve(strict=True)
    control=secrets.token_bytes(32)
    fn=root/"source"/"invoice"
    fn.mkdir(parents=True)
    (fn/"index.ts").write_text(v3_joint_edge_smoke.INVOICE)
    bundle={}
    point={}
    report=dict(scope="disposable-k3s-single-to-single",restoreMode="streamed base backup")
    def source(call,args,journal,join):
        lab_only(args,args.database_node)
        sql(call,v3_capacity.SEED)
        call("rollout","restart","deployment/shop-rest")
        call("rollout","status","deployment/shop-rest","--timeout=90s")
        session=core_apps_smoke.verify(call,"shop-storage",None)
        first=probe(call,session)
        report.update(sourceRealtimeJoinMs=first["joinMs"],sourceSocketAttempts=first["attempts"])
        session["order"]=first["oid"]
        report["lastOrderUTC"]=sql(call,v3_recovery.CLOCK.replace("clock_timestamp()","max(placed_at)")+
                                  " FROM public.p5_orders WHERE NOT fixture")
        config=workloads.render("lab","shop","shop-api",fn.parent)["items"][0]
        files=json.loads(call("get","configmap/"+config["metadata"]["name"],"-o","json"))["data"]
        require(files==config["data"],"unexpected function source")
        keys=json.loads(call("get","secret/shop-pg-keys","-o","json"))
        bundle.update(cluster=args.authorize_cluster,session=session,objects=first["objects"],
            keys=keys["data"],files=files,
            storage=json.loads(call("get","secret/shop-s3","-o","json"))["data"]["AWS_ACCESS_KEY_ID"])
        r=v3_recovery.snapshot(journal.path)
        with v3_recovery.lock(root):
            item=v3_recovery.create(call,r,root)
            point.update(item)
            bundle.update(sourceState=r,sourceKeys=keys["metadata"])
            v3_joint_assets.seal_inputs(manager,root,control,item,bundle)
            bundle.clear()
        report["baseEndLSN"]=item["meta"]["endLSN"]
        # A post-backup canary must not be present at the destination.
        sql(call,"CREATE TABLE public.source_only(id int)")
        report["sourceStopUTC"]=sql(call,v3_recovery.CLOCK)
        print("source confirmed, full backup and objects captured",flush=True)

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
        restored_probe=probe(call,bundle["session"],bundle["objects"])
        report.update(targetRealtimeJoinMs=restored_probe["joinMs"],targetSocketAttempts=restored_probe["attempts"])
        core_apps_smoke.verify(call,"shop-storage",bundle["session"])
        audit=json.loads(sql(call,v3_capacity.AUDIT))
        require(audit["orders"]==2 and audit["inventory"] and audit["history"]==100000,"order audit failed")
        report.update(distinctClusters=True,distinctObjectCredentials=True,originalKeys=True,sourceCanaryAbsent=True,
             objectsVerified=len(bundle["objects"]),sessionRefresh=True,realtimeHeartbeat=True,realtimeBroadcast=True,signedFunction=True,
             verifiedOrders=2,inventory=True,confirmedOrdersLost=0,
             businessRecoverySeconds=round(time.monotonic()-started,3))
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
            v3_archive.verify(repo/fresh["ref"],fresh["meta"])
            report["newBackupVerified"]=True
    v3_smoke.run(source,evolving=True,bind_images=bind,functions_dir=fn.parent)
    print("source lab removed, provisioning independent target",flush=True)
    started=time.monotonic()
    bundle.update(v3_joint_assets.open_inputs(manager,root,control,point))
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
        result=exercise(Path(folder),opts.bind_images)
        json.dump(result,out,indent=2)
        out.write("\n")
        print(json.dumps(result),flush=True)
