// Isolated shop RPC only. No signing key or successful JWT result is stored here.
'use strict'
const http = require('node:http')
const {spawn} = require('node:child_process')
const readline = require('node:readline')
const {Catalog} = require('./shop_catalog.cjs')

// Group only requests that were already waiting when the primary query began.
// A later request may follow a commit and must get a new primary snapshot.
function versionLookup(rpc, stats) {
  // Index by catalog page without concatenating or hashing the entire JWT
  // for each request. A slot is kept only until this turn's dispatch.
  const pages = new Array(2000)
  let batch=[]
  function flush() {
    const work=batch
    batch=[]
    // Detach the whole batch before starting any RPC. In particular, a
    // reentrant read cannot attach to an already launched snapshot.
    for(const item of work) pages[item.key]=undefined
    for(const item of work) {
      try { item.resolve(rpc(item.auth,3,item.sku)) }
      catch(error) { item.reject(error) }
    }
  }
  return (auth, sku) => {
    const key=sku%2000
    const head=pages[key]
    for(let item=head;item;item=item.next) {
      if(item.auth===auth) {
        stats.versionJoined++
        return item.promise
      }
    }
    const item={key,auth,sku,next:head}
    item.promise=new Promise((resolve,reject)=>{item.resolve=resolve;item.reject=reject})
    pages[key]=item
    if(!batch.length)setImmediate(flush)
    batch.push(item)
    return item.promise
  }
}

function macReader(helper, domain, mode, port) {
  if (helper===undefined) return
  const {lstatSync}=require('node:fs')
  if (!domain || mode!=='catalog' || !require('node:path').isAbsolute(helper) ||
      Number(port)===28761 || process.env.NODE_TLS_REJECT_UNAUTHORIZED==='0')
    throw Error('invalid Mac fixture')
  const file=lstatSync(helper)
  if (!file.isFile() || file.uid!==process.getuid() || (file.mode&0o022) || !(file.mode&0o100))
    throw Error('untrusted reader')
  return helper
}

function reader(namespace, db, schema, stats, helper) {
  let proc, seq = 0, batch = []
  const pending = new Map()
  function connect() {
    const child = helper ? spawn(helper,[],{stdio:['pipe','pipe','ignore'],
      env:{PATH:process.env.PATH,HOME:process.env.HOME}}) :
      spawn('k3s',['kubectl','-n',namespace,'exec','-i','deployment/'+db,
      '-c','postgres','--','psql','-XAtqw','-h','/tmp','-U','supabase_admin','-d','postgres','-v','ON_ERROR_STOP=1'],
      {stdio:['pipe','pipe','ignore']})
    proc = child
    const close=()=>{
      if (proc!==child) return
      proc = null
      for (const finish of [...pending.values()]) finish(null)
    }
    child.on('close',close).on('error',close)
    child.stdin.on('error',()=>child.kill())
    readline.createInterface({input:child.stdout}).on('line',line=>{
      try {
        const [id,row]=JSON.parse(line)
        pending.get(id)?.(row)
      } catch { child.kill() }
    })
    child.stdin.write("SET default_transaction_read_only=on; SET statement_timeout='500ms';\n"+
      "PREPARE pages(bigint[],int[]) AS SELECT json_build_array(id, CASE WHEN pg_is_in_recovery() "+
      "AND NOT pg_is_wal_replay_paused() THEN "+schema+".read_page(k) END) FROM unnest($1,$2) AS q(id,k);\n")
  }
  function flush() {
    const items=batch.filter(([id])=>pending.has(id))
    batch=[]
    if (!items.length) return
    if (!proc) connect()
    const ids=items.map(([id])=>id), keys=items.map(([,key])=>key)
    stats.replicaStatements++
    proc.stdin.write('EXECUTE pages(ARRAY['+ids+']::bigint[],ARRAY['+keys+']);\n')
  }
  const read=key=>new Promise(resolve=>{
    if(!Number.isInteger(key)||key<0||key>=2000||pending.size>=64)return resolve(null)
    const id=++seq
    const finish=row=>{clearTimeout(timer);pending.delete(id);resolve(row)}
    const timer=setTimeout(()=>finish(null),250)
    pending.set(id,finish)
    if (!batch.length) setImmediate(flush)
    batch.push([id,key])
  })
  read.close=()=>proc?.kill()
  return read
}

function gateway(mode,rpc,read,stats) {
  const lookup = versionLookup(rpc,stats)
  const cache = new Catalog(read)
  const encoded = new WeakMap()
  return {
    stats:()=>({...cache.stats,...stats}),
    async request(auth, op, sku) {
      if (mode==='catalog' && op===0) {
        const [status,body]=await lookup(auth,sku)
        if(status!==200)return [status,body]
        const version=JSON.parse(body)
        if(typeof version==='string' && version.length) {
          const rows=await cache.get(sku%2000,version)
          if(rows) {
            if(!encoded.has(rows)) encoded.set(rows,Buffer.from(JSON.stringify(rows)))
            return [200,encoded.get(rows)]
          }
        }
        cache.stats.fallback++
      }
      // Always forward writes once. A timeout is not evidence of rollback.
      return rpc(auth,op,sku)
    }
  }
}

function serve([namespace,db,schema,host,port,mode],local) {
  if(![namespace,db].every(x=>/^[a-z0-9-]+$/.test(x))||!/^sbi_shop_[a-z0-9]+$/.test(schema)||
    !require('node:net').isIPv4(host)||!['plain','catalog'].includes(mode))throw Error('invalid fixture')
  if(local && (host!=='127.0.0.1'||mode!=='plain'||!Number.isInteger(local.port)||
      local.port<1||local.port>65535))throw Error('invalid local fixture')
  const path='/rpc/'+schema
  const domain=process.env.SBI_SHOP_HTTPS
  const helper=macReader(process.env.SBI_SHOP_MAC_READER,domain,mode,port)
  if(domain && (local || host!=='127.0.0.1'|| !/^[a-z0-9.-]+$/.test(domain) ||
      process.env.SBI_SHOP_REST_SERVICE || !process.env.SBI_SHOP_ANON))throw Error('invalid HTTPS fixture')
  const transport=domain?require('node:https'):http
  // The Mac client sends bursts through the private tunnel. Keep the established
  // TLS sockets between bursts without increasing the in-flight connection cap.
  const agent=new transport.Agent({keepAlive:true,maxSockets:80,maxFreeSockets:domain?80:8,timeout:5000})
  const direct=process.env.SBI_SHOP_PORT
  if(direct && (host!=='127.0.0.1'||domain||local||direct!=='18762'))throw Error('invalid local comparison')
  const route=domain?{host,port:helper?28761:443,servername:domain,path:'/rest/v1'+path}:{host,port:direct?Number(direct):local?.port??3000,path}
  const apikey=domain && process.env.SBI_SHOP_ANON
  const durations=[]
  if(domain || direct)setInterval(()=>{
    const times=durations.splice(0).sort((a,b)=>a-b)
    if(times.length)console.log(JSON.stringify({at:Date.now(),n:times.length,
      ms:times.reduce((a,b)=>a+b,0),p95:times[Math.floor(times.length*.95)]}))
  },1000).unref()
  const stats={versionJoined:0, replicaStatements:0}
  const rpc=(authorization,op,sku)=>new Promise((resolve,reject)=>{
    const body=JSON.stringify({op,sku})
    const start=domain?performance.now():0
    const length=Buffer.byteLength(body)
    // Never share a mutable header object across authenticated requests.
    const headers=domain
      ? {host:domain,apikey,authorization,'Content-Type':'application/json','Content-Length':length}
      : {authorization,'Content-Type':'application/json','Content-Length':length}
    const upstream=transport.request({host:route.host,port:route.port,servername:route.servername,
      path:route.path,method:'POST',agent,headers},r=>{
      let first, parts
      r.on('data',chunk=>{
        if(!first)first=chunk
        else if(parts)parts.push(chunk)
        else parts=[first,chunk]
      })
      r.on('end',()=>{
        if(domain)durations.push(performance.now()-start)
        resolve([r.statusCode,parts?Buffer.concat(parts):first??Buffer.alloc(0)])
      })
      r.on('error',reject)
    })
    upstream.on('error',reject).setTimeout(5000,()=>upstream.destroy())
    upstream.end(body)
  })
  const service=!local && process.env.SBI_SHOP_REST_SERVICE
  const router=(service || local?.routed) && require('./shop_router.cjs').createRouter({
    path,endpoints:local ? [host] : [],port:local?.port??3000
  })
  const read=reader(namespace,db,schema,stats,helper)
  const app=gateway(mode,router ? router.rpc.bind(router) : rpc,read,stats)
  const server=http.createServer((req,res)=>{
    function send(code,body) {
      res.writeHead(code,{'Content-Type':'application/json','Cache-Control':'no-store','Content-Length':Buffer.byteLength(body)})
      res.end(body)
    }
    const auth=req.headers.authorization
    if(req.method!=='POST'||req.url!==path||!auth||!(Number(req.headers['content-length'])<=128)){
      req.resume()
      return send(400,'{}')
    }
    let raw=''
    req.on('data',chunk=>{raw+=chunk})
    req.on('error',()=>res.destroy())
    req.on('end',async()=>{
      try {
        const {op,sku}=JSON.parse(raw)
        if(![0,1,2].includes(op)||!Number.isInteger(sku)||sku<1||sku>50000)return send(400,'{}')
        send(...await app.request(auth,op,sku))
      } catch {send(502,'{}')}
    })
  })
  let stop, started=false
  const listen=()=>{
    if(started)return
    started=true
    server.listen(Number(port),'127.0.0.1',()=>console.log('ready'))
  }
  process.on('SIGTERM',()=>{
    if(stop)stop()
    read.close()
    console.log(JSON.stringify({...app.stats(),routing:router ? router.stats() : undefined}))
    if(router)router.close()
    process.exit(0)
  })
  if(service){
    stop=require('./shop_endpoints.cjs').watchEndpoints(namespace,service,(ips,elapsedMs)=>{
      router.update(ips)
      console.log(JSON.stringify({time:Date.now(),elapsedMs,count:ips.length}))
      if(ips.length)listen()
    })
  } else listen()
}
module.exports={gateway,serve}
if(require.main===module)serve(process.argv.slice(2))
