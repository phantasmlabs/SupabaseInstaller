// Dedicated project REST ingress. No service-role credential or Kubernetes admin access.
'use strict'
const https = require('node:https')
const fs = require('node:fs')
const {snapshot} = require('./shop_endpoints.cjs')

function discover(config, update, fetch, {interval=2500,lease=10000}={}) {
  const {namespace, service, uid, operation}=config
  const selector=encodeURIComponent('kubernetes.io/service-name='+service)
  let stop=false,timer,expiry,healthy=false
  function withdraw(){
    if(stop)return
    healthy=false
    update([])
  }
  async function poll(){
    try {
      const [svc,page]=await Promise.all([
        fetch('/api/v1/namespaces/'+namespace+'/services/'+service),
        fetch('/apis/discovery.k8s.io/v1/namespaces/'+namespace+'/endpointslices?labelSelector='+selector)
      ])
      if(stop)return
      let ips
      const nodes=new Map()
      try {
        if(page.kind!=='EndpointSliceList'||page.metadata?.continue || !Array.isArray(page.items))throw Error()
        // Typed Kubernetes lists omit kind on each item, unlike kubectl's List.
        const slices=page.items.map(item=>({kind:'EndpointSlice',...item}))
        ips=snapshot([svc,...slices],namespace,service,{uid,owner:operation}).ips
        // Placement hints cannot add endpoints. The validated snapshot
        // above remains the sole source of routable IPs.
        for (const slice of slices) {
          if (slice.kind!=='EndpointSlice' || slice.addressType!=='IPv4' ||
              slice.metadata.deletionTimestamp ||
              slice.metadata.labels?.['kubernetes.io/service-name']!==service) continue
          for (const ep of slice.endpoints) {
            if (ep.conditions?.ready!==true || ep.conditions.terminating ||
                ep.conditions.serving===false) continue
            const ip=ep.addresses[0]
            nodes.set(ip,nodes.has(ip) && nodes.get(ip)!==ep.nodeName ? null : ep.nodeName)
          }
        }
      } catch {
        clearTimeout(expiry)
        withdraw()
        return
      }
      clearTimeout(expiry)
      expiry=setTimeout(withdraw,lease)
      healthy=true
      update(ips,nodes)
    } catch {
      // Transport errors cannot extend an endpoint lease.
      if(!healthy)withdraw()
    } finally {
      if(!stop)timer=setTimeout(poll,interval)
    }
  }
  poll()
  return ()=>{stop=true;clearTimeout(expiry);clearTimeout(timer)}
}

function api(root){
  const ca=fs.readFileSync(root+'/ca.crt')
  const agent=new https.Agent({keepAlive:true,maxSockets:2})
  return path=>new Promise((resolve,reject)=>{
    const token=fs.readFileSync(root+'/token','utf8').trim()
    const req=https.get({hostname:'127.0.0.1',port:6443,path,ca,agent,
      headers:{Authorization:'Bearer '+token}},res=>{
      let length=0
      const chunks=[]
      res.on('error',reject)
      res.on('data',part=>{
        length+=part.length
        if(length>1024*1024)return res.destroy(Error('Kubernetes response too large'))
        chunks.push(part)
      })
      res.on('end',()=>{
        if(res.statusCode!==200)return reject(Error('Kubernetes response rejected'))
        try {resolve(JSON.parse(Buffer.concat(chunks)))} catch(err){reject(err)}
      })
    })
    const timeout=setTimeout(()=>req.destroy(Error('Kubernetes timeout')),3000)
    req.on('error',reject).on('close',()=>clearTimeout(timeout))
  })
}

// One local snapshot per reporting interval, never on the request path.
// Missing, malformed and incomplete samples withdraw the optional bias.
function cpuSnapshot(dir) {
  const path=dir+'/node-cpu.json'
  try {
    const file=fs.lstatSync(path)
    if (file.isFile() && file.size<=65536) return JSON.parse(fs.readFileSync(path,'utf8'))
  } catch {}
  return null
}

function main(root){
  const config=JSON.parse(fs.readFileSync(root+'/project.json','utf8'))
  const {namespace,service,operation,uid,port,poolSize}=config
  const name=/^[a-z][a-z0-9-]{0,61}[a-z0-9]$/
  if(!name.test(namespace)||!name.test(service)||!service.endsWith('-rest')||
      !/^[a-f0-9]{32}$/.test(operation)||!uid||!Number.isInteger(port)||port<1024||port>65535||
      !Number.isInteger(poolSize)||poolSize<1||poolSize>64)throw Error('invalid project')
  const dispatcher=require('./rest_dispatch.cjs').createDispatcher({
    poolSize,headroom:0,offloadNode:process.env.SBI_REST_OFFLOAD_NODE || ''
  })
  const server=require('./rest_proxy.cjs').createProxy(dispatcher)
  let last=null
  const stop=discover(config,(ips,nodes=new Map())=>{
    const key=JSON.stringify(ips.map(ip=>[ip,nodes.get(ip)]))
    if(key!==last){dispatcher.update(ips,nodes);last=key}
  },api(root))
  server.listen(port,'127.0.0.1')
  const report=()=>{
    if (process.env.SBI_REST_OFFLOAD_NODE)
      dispatcher.updateCpu(cpuSnapshot('/run/sbi-rest-gateway-cpu'))
    const stats=dispatcher.stats()
    fs.writeFileSync(process.env.RUNTIME_DIRECTORY+'/stats.tmp',JSON.stringify({time:Date.now(),...stats}),{mode:0o600})
    fs.renameSync(process.env.RUNTIME_DIRECTORY+'/stats.tmp',process.env.RUNTIME_DIRECTORY+'/stats.json')
  }
  const timer=setInterval(report,1000)
  process.once('SIGTERM',()=>{
    server.close(()=>{clearInterval(timer);stop();dispatcher.close();process.exit(0)})
    server.closeIdleConnections?.()
  })
}
module.exports={discover,cpuSnapshot}
if(require.main===module)main(process.argv[2])
