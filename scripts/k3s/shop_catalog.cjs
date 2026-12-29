// Loopback shop experiment. Every hit must first pass the original JWT/claims
// checks at the primary. Only shared catalog pages are eligible for reuse.
'use strict'
const http = require('node:http')
const {spawn} = require('node:child_process')
const readline = require('node:readline')

class Catalog {
  constructor(read) {
    this.read = read
    this.pages = new Map()
    this.pending = new Map()
    this.stats = {hit:0, replica:0, fallback:0, joined:0, invalidated:0}
  }
  async get(key, version) {
    const last = this.pages.get(key)
    if (last?.version === version) {
      this.stats.hit++
      return last.rows
    }
    if (last) {
      this.stats.invalidated++
      this.pages.delete(key)
    }
    const id = key + '/' + version
    if (this.pending.has(id)) {
      this.stats.joined++
      return this.pending.get(id)
    }
    const task = this.read(key).then(row=>{
      if (!row || row.version !== version || !Array.isArray(row.rows) || row.rows.length !== 20) return null
      this.stats.replica++
      this.pages.set(key,row)
      return row.rows
    }).catch(()=>null).finally(()=>this.pending.delete(id))
    this.pending.set(id,task)
    return task
  }
}

function reader(namespace, deployment, schema) {
  let proc
  const pending = new Map()
  let seq=0
  function connect() {
    const child=spawn('k3s',['kubectl','-n',namespace,'exec','-i','deployment/'+deployment,
      '-c','postgres','--','psql','-XAtqw','-h','/tmp','-U','supabase_admin','-d','postgres','-v','ON_ERROR_STOP=1'],
      {stdio:['pipe','pipe','ignore']})
    const close=()=>{
      if(proc!==child)return
      proc=null
      for(const finish of [...pending.values()])finish(null)
    }
    proc=child
    child.on('close',close).on('error',close)
    child.stdin.on('error',()=>child.kill())
    readline.createInterface({input:child.stdout}).on('line',line=>{
      try {
        const [id,row]=JSON.parse(line)
        pending.get(id)?.(row)
      } catch {child.kill()}
    })
    child.stdin.write("SET default_transaction_read_only=on; SET statement_timeout='500ms';\n")
  }
  return key=>new Promise(resolve=>{
    if(!Number.isInteger(key)||key<0||key>=2000||pending.size>=64)return resolve(null)
    if(!proc)connect()
    const id=++seq
    const finish=row=>{clearTimeout(timer);pending.delete(id);resolve(row)}
    const timer=setTimeout(()=>finish(null),250)
    pending.set(id,finish)
    // Version and rows are evaluated under the same standby statement snapshot.
    proc.stdin.write("SELECT json_build_array("+id+",CASE WHEN pg_is_in_recovery() AND NOT pg_is_wal_replay_paused() THEN "+schema+".read_page("+key+") END);\n")
  })
}

function serve([namespace,db,schema,host,port,mode]){
  if(![namespace,db].every(x=>/^[a-z0-9-]+$/.test(x))||!/^sbi_shop_[a-z0-9]+$/.test(schema)||
    !require('node:net').isIPv4(host)||!['plain','catalog'].includes(mode))throw Error('invalid fixture')
  const pool=new http.Agent({keepAlive:true,maxSockets:80,maxFreeSockets:8,timeout:5000})
  const catalog=new Catalog(reader(namespace,db,schema))
  const path='/rpc/'+schema
  const rpc=(authorization,op,sku)=>new Promise((resolve,reject)=>{
    const body=JSON.stringify({op,sku})
    const upstream=http.request({host,port:3000,path,method:'POST',agent:pool,
      headers:{authorization,'Content-Type':'application/json','Content-Length':Buffer.byteLength(body)}},r=>{
      const chunks=[]
      r.on('data',chunk=>chunks.push(chunk))
      r.on('end',()=>resolve([r.statusCode,Buffer.concat(chunks)]))
      r.on('error',reject)
    })
    upstream.on('error',reject).setTimeout(5000,()=>upstream.destroy())
    upstream.end(body)
  })
  const server=http.createServer(async(req,res)=>{
    const send=(code,body)=>{res.writeHead(code,{'Content-Type':'application/json','Cache-Control':'no-store'});res.end(body)}
    try {
      if(req.method!=='POST'||req.url!==path||!req.headers.authorization||
         !(Number(req.headers['content-length'])<=128))return send(400,'{}')
      let raw=''
      for await(const part of req)raw+=part
      const {op,sku}=JSON.parse(raw)
      if(![0,1,2].includes(op)||!Number.isInteger(sku)||sku<1||sku>50000)return send(400,'{}')
      if(mode==='catalog'&&op===0){
        const [code,data]=await rpc(req.headers.authorization,3,sku)
        if(code!==200)return send(code,data)
        const version=JSON.parse(data)
        if(typeof version==='string'&&version.length){
          const rows=await catalog.get(sku%2000,version)
          if(rows)return send(200,JSON.stringify(rows))
        }
        catalog.stats.fallback++
      }
      send(...await rpc(req.headers.authorization,op,sku))
    } catch {send(502,'{}')}
  })
  process.on('SIGTERM',()=>{console.log(JSON.stringify(catalog.stats));process.exit(0)})
  server.listen(Number(port),'127.0.0.1',()=>console.log('ready'))
}
module.exports={Catalog}
if(require.main===module)serve(process.argv.slice(2))
