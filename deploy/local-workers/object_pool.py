"""Install a dedicated four-volume object store in the local lab.
Run from the lab directory, with Storage writes quiesced for the initial copy.
No source files are removed. Re-running never overwrites existing objects.
"""
import json, os, secrets, subprocess, time
from pathlib import Path

os.umask(0o077)
def dc(*args,data=None):
    return subprocess.check_output(['docker','compose','-p','sbi-full','--env-file','.env','-f','compose.yml',*args],input=data,timeout=100)
p=Path('compose.yml')
cfg=json.loads(p.read_text())
services=cfg['services']
key=Path('object-pool.json')
if not key.exists():
    key.write_text(json.dumps({'accessKeyId':'lab'+secrets.token_hex(8),'secretAccessKey':secrets.token_hex(32)}))
secret=json.loads(key.read_text())
nodes=['objects'+str(i) for i in range(1,5)]
for n in nodes:
    cfg['volumes'][n]={}
    services[n]=dict(image='cgr.dev/chainguard/minio:latest',networks=['apps'],restart='unless-stopped',
        volumes=[n+':/data'],command=['server','http://objects{1...4}:9000/data'],
        environment={'MINIO_ROOT_USER':secret['accessKeyId'],'MINIO_ROOT_PASSWORD':secret['secretAccessKey'],
            'MINIO_BROWSER':'off','MINIO_UPDATE':'off','GOMAXPROCS':'2'})
p.write_text(json.dumps(cfg,indent=2))
dc('up','-d','--no-deps',*nodes)
for _ in range(40):
    try:
        dc('exec','-T','controller','curl','-fsS','http://objects1:9000/minio/health/cluster')
        break
    except subprocess.CalledProcessError:time.sleep(2)
else:raise RuntimeError('object pool quorum not reached')
up=Path('upstream.cfg')
if 'listen object-pool' not in up.read_text():
    with up.open('a') as f:
        f.write('\nlisten object-pool\n  mode tcp\n  bind 127.0.0.1:9900\n  option httpchk\n  http-check send meth GET uri /minio/health/live ver HTTP/1.1 hdr Host objects\n')
        for n in nodes:f.write(f'  server {n} {n}:9000 check\n')
text=up.read_text()
if 'option httpchk GET /minio/health/live' in text:
    up.write_text(text.replace('option httpchk GET /minio/health/live','option httpchk\n  http-check send meth GET uri /minio/health/live ver HTTP/1.1 hdr Host objects'))
for i in (1,2):
    dc('restart',f'upstream-{i}')
    time.sleep(4)
if Path('objects-enabled').exists():
    raise RuntimeError('already configured')
def inventory():
    primary=json.loads(dc('exec','-T','controller','cat','/ops/status.json'))['database']['primary']
    if primary not in ['node-a','node-b','node-c']:raise RuntimeError('primary unavailable')
    sql="select coalesce(json_object_agg('stub/'||bucket_id||'/'||name||'/'||version,metadata->>'mimetype'),'{}') from storage.objects"
    return json.loads(dc('exec','-T','-u','postgres',primary,'psql','-U','postgres','-XAtc',sql))
files=inventory()
js="""
const {S3Client,HeadBucketCommand,CreateBucketCommand,GetObjectCommand,PutObjectCommand}=require('@aws-sdk/client-s3')
const fs=require('fs'),path=require('path')
const {credentials,files}=JSON.parse(fs.readFileSync(0,'utf8'))
const client=new S3Client({endpoint:'http://127.0.0.1:9900',region:'us-east-1',forcePathStyle:true,
 credentials})
async function run(){
 const Bucket='lab-files-ha'
 try{await client.send(new HeadBucketCommand({Bucket}))}catch(e){if(e.$metadata?.httpStatusCode!==404)throw e;await client.send(new CreateBucketCommand({Bucket}))}
 let checked=0
 const dir='/var/lib/storage/local'
 for(const file of fs.readdirSync(dir,{recursive:true,withFileTypes:true})){
 if(!file.isFile())continue
 const abs=path.join(file.parentPath||file.path,file.name),Key=path.relative(dir,abs)
 const Body=fs.readFileSync(abs)
 if(!/^[a-f0-9-]{36}$/.test(file.name))throw Error('unknown file format')
 if(!Object.hasOwn(files,Key))throw Error('unexpected object')
 const ContentType=files[Key]||'application/octet-stream'
 try{await client.send(new PutObjectCommand({Bucket,Key,Body,ContentType,IfNoneMatch:'*'}))}
 catch(e){if(e.$metadata?.httpStatusCode!==412)throw e}
 const r=await client.send(new GetObjectCommand({Bucket,Key}))
 if(!Body.equals(Buffer.from(await r.Body.transformToByteArray())))throw Error('readback failed')
 checked++
 }
 console.log(checked)
}
run().catch(e=>{console.error(e.name);process.exit(1)})
"""
count=int(dc('exec','-T','storage-1','node','-e',js,data=json.dumps(dict(credentials=secret,files=files)).encode()))
print('byte-verified objects',count)
if count!=len(files) or files!=inventory():raise RuntimeError('review local inventory before cutover')
Path('objects-enabled').touch()
from settings import storage_environment
for i in (1,2,3):
    storage_environment({'values':{'storage':json.dumps({'backend':'local','s3CompatibleApi':False})}},services[f'storage-{i}']['environment'])
p.write_text(json.dumps(cfg,indent=2))
for i in (1,2):
    dc('up','-d','--no-deps',f'storage-{i}')
    time.sleep(6)

