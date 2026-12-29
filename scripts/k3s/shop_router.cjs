// Loopback shop gateway. Its caller supplies only verified, ready REST Pod IPs.
// The local in-flight limit counts PostgREST requests, not PostgreSQL sessions.
'use strict'
const http = require('node:http')
const {isIPv4} = require('node:net')
const {performance} = require('node:perf_hooks')

function createRouter({path, endpoints=[], port=3000, poolSize=4, maxQueue=96, maxWaitMs=1200}) {
  if (!/^\/rpc\/sbi_shop_[a-z0-9]+$/.test(path) ||
      ![port,poolSize,maxQueue,maxWaitMs].every(n=>Number.isSafeInteger(n) && n>0) ||
      port>65535 || poolSize>64 || maxQueue>2048 || maxWaitMs>5000) throw Error('invalid router')
  const pods = new Map(), queue = []
  const totals = {probes:0, probeErrors:0, dispatched:0, rejected:0, expired:0,
    queuePeak:0, maxQueueMs:0, poolTimeouts:0, transportErrors:0, reductions:0}
  let closed = false

  function post(pod, auth, op, sku) {
    return new Promise((resolve,reject)=>{
      const body=JSON.stringify({op,sku})
      const req=http.request({host:pod.ip,port,path,method:'POST',agent:pod.agent,
        headers:{authorization:auth,'Content-Type':'application/json','Content-Length':Buffer.byteLength(body)}},
      res=>{
        const chunks=[]
        res.on('data',part=>chunks.push(part))
        res.on('error',reject)
        res.on('end',()=>resolve([res.statusCode,chunks.length===1?chunks[0]:Buffer.concat(chunks)]))
      })
      const timer=setTimeout(()=>req.destroy(Error('REST deadline')),5000)
      req.on('error',reject).on('close',()=>clearTimeout(timer))
      req.end(body)
    })
  }

  // Never send a mutation as a probe. Never use a probe's result as a
  // response or as proof of authentication for any subsequent request.
  function warm(auth, sku=1) {
    const probes=[]
    for (const pod of pods.values()) {
      if (pod.ready || pod.retry) continue
      if (!pod.probe) {
        totals.probes++
        pod.probe=post(pod,auth,3,sku).then(([status])=>status===200,()=>false).then(ok=>{
          pod.probe=null
          if (pods.get(pod.ip)!==pod) return pod.agent.destroy()
          pod.ready=ok
          if (!ok) {
            totals.probeErrors++
            pod.retry=setTimeout(()=>{pod.retry=null; drain()},250)
          }
          drain()
        })
      }
      probes.push(pod.probe)
    }
    return Promise.all(probes)
  }

  // Slow start and additive recovery. Reserve a separate HTTP agent per
  // endpoint so service-level keepalive cannot pin a burst to a single pod.
  async function send(pod, job) {
    const start=performance.now()
    totals.maxQueueMs=Math.max(totals.maxQueueMs,Math.round(start-job.at))
    totals.dispatched++
    pod.sent++
    pod.active++
    pod.peak=Math.max(pod.peak,pod.active)
    let result
    try {
      result=await post(pod,job.auth,job.op,job.sku)
      if (result[0]===504 && result[1].includes('PGRST003')) totals.poolTimeouts++
    } catch {
      totals.transportErrors++
      // A lost reply can follow a committed order. Do not retry.
      result=[502,Buffer.from('{}')]
    }
    const elapsed=performance.now()-start
    pod.active--
    if (result[0]>=500 || elapsed>250) {
      if (pod.limit>1) totals.reductions++
      pod.limit=Math.max(1, Math.floor(pod.limit/2))
      pod.good=0
      if (result[0]>=500) {
        pod.ready=false
        if (pods.get(pod.ip)===pod && !pod.retry) {
          pod.retry=setTimeout(()=>{pod.retry=null; drain()},250)
        }
      }
    } else if (result[0]===200 && pod.limit<poolSize && ++pod.good>=pod.limit) {
      pod.limit++
      pod.good=0
    }
    job.resolve(result)
    if (pods.get(pod.ip)!==pod && !pod.active) pod.agent.destroy()
    drain()
  }

  function expire(job) {
    if (job.timer) clearTimeout(job.timer)
    totals.expired++
    job.resolve([503,Buffer.from('{}')])
  }

  function drain() {
    while (queue.length) {
      const job=queue[0]
      if (performance.now()-job.at>=maxWaitMs) {
        queue.shift()
        expire(job)
        continue
      }
      let best
      for (const pod of pods.values()) {
        if (!pod.ready || pod.active>=pod.limit) continue
        if (!best || pod.active/pod.limit<best.active/best.limit ||
            (pod.active/pod.limit===best.active/best.limit && pod.sent<best.sent)) best=pod
      }
      if (!best) {
        warm(job.auth,job.sku)
        return
      }
      queue.shift()
      clearTimeout(job.timer)
      send(best,job)
    }
  }

  function rpc(auth,op,sku) {
    if (closed || queue.length>=maxQueue) {
      totals.rejected++
      return Promise.resolve([503,Buffer.from('{}')])
    }
    warm(auth,sku)
    return new Promise(resolve=>{
      const job={auth,op,sku,resolve,at:performance.now()}
      queue.push(job)
      drain()
      if (queue.length) {
        totals.queuePeak=Math.max(totals.queuePeak,queue.length)
        job.timer=setTimeout(()=>{
          const i=queue.indexOf(job)
          if (i>=0) {
            queue.splice(i,1)
            expire(job)
          }
        },maxWaitMs)
      }
    })
  }

  function update(ips) {
    if (!Array.isArray(ips) || !ips.every(isIPv4)) throw Error('invalid pod IP')
    if (closed) return
    for (const [ip,pod] of pods) {
      if (ips.includes(ip)) continue
      pods.delete(ip)
      clearTimeout(pod.retry)
      if (!pod.active) pod.agent.destroy()
    }
    for (const ip of ips) {
      if (!pods.has(ip)) pods.set(ip,{ip,active:0,peak:0,limit:1,good:0,sent:0,ready:false,
        agent:new http.Agent({keepAlive:true,maxSockets:poolSize,maxFreeSockets:poolSize,timeout:5000})})
    }
    if (queue.length) warm(queue[0].auth,queue[0].sku)
    drain()
  }

  function close() {
    update([])
    closed=true
    for (const job of queue.splice(0)) {
      clearTimeout(job.timer)
      totals.rejected++
      job.resolve([503,Buffer.from('{}')])
    }
  }

  function stats() {
    return {...totals,queued:queue.length,pods:[...pods.values()].map(
      ({ip,active,peak,limit,sent,ready})=>({ip,active,peak,limit,sent,ready}))}
  }
  update(endpoints)
  return {rpc,update,close,stats,warm}
}

module.exports={createRouter}
