// Only project discovery may supply Pod IPs. This scheduler handles leases,
// never request bodies or credentials. A lease is dispatched at most once.
'use strict'
const http = require('node:http')
const {isIPv4} = require('node:net')
const {performance} = require('node:perf_hooks')

function validNode(value) {
  return typeof value==='string' && value.length<=253 && value.split('.').every(
    label=>/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label))
}

function createDispatcher({poolSize=4, headroom=1, maxQueue=96, maxWaitMs=1200,
                           port=3000, readyPort=3001, endpoints=[], offloadNode=""}={}) {
  if (![poolSize,maxQueue,maxWaitMs,port,readyPort].every(n=>Number.isSafeInteger(n) && n>0) ||
      ![0,1].includes(headroom) || poolSize>64 || maxQueue>2048 || maxWaitMs>5000 ||
      port>65535 || readyPort>65535) throw Error('invalid REST dispatch limits')

  if (typeof offloadNode!=="string" || (offloadNode && !validNode(offloadNode)))
    throw Error("invalid offload node")
  let groups = [], tie = 0, cpu = null
  const spillMs = Math.min(250, maxWaitMs/3)
  const pods = new Map(), queue = new Set()
  const counters = {probes:0, probeErrors:0, dispatched:0, rejected:0, expired:0, cancelled:0,
    queuePeak:0, maxQueueMs:0, reductions:0, transportErrors:0, upstream504:0}
  const ceiling = poolSize + headroom
  let closed = false, wake = null, wakeAt = 0

  // Readiness is checked without client credentials on the PostgREST admin
  // port. Disable this backend until the check succeeds, even during bursts.
  function probe(pod) {
    if (pods.get(pod.ip)!==pod || pod.probe || pod.retry) return
    counters.probes++
    let done = false
    const req = pod.probe = http.get({host:pod.ip, port:readyPort, path:'/ready', agent:false}, res=>{
      res.on('error',()=>finish(false))
      res.on('end',()=>finish(res.complete && res.statusCode===200))
      res.resume()
    })
    const timer = setTimeout(()=>req.destroy(Error('readiness deadline')), 1500)
    req.on('error',()=>finish(false))
    req.on('close',()=>finish(false))
    function finish(ok) {
      if (done) return
      done = true
      clearTimeout(timer)
      pod.probe = null
      if (pods.get(pod.ip)!==pod) return
      if (ok) {
        pod.ready = true
        pod.backoff = 250
        drain()
      } else {
        counters.probeErrors++
        pod.retry = setTimeout(()=>{ pod.retry=null; probe(pod) }, pod.backoff)
        pod.backoff = Math.min(5000,pod.backoff*2)
      }
    }
  }

  // Break utilization ties by recency. A newly admitted pod must not
  // receive every quiet-period request until it matches historical counts.
  function leastBusy(members) {
    let best
    for (const pod of members) {
      if (!pod.ready || pod.active>=pod.limit) continue
      if (!best || pod.active/pod.limit < best.active/best.limit ||
          (pod.active/pod.limit===best.active/best.limit && pod.lastSent<best.lastSent)) best=pod
    }
    return best
  }

  // CPU never adds capacity. With a persistent backlog every returned slot
  // would be refilled immediately, so a tie breaker alone cannot offload work.
  function updateCpu(sample) {
    cpu=null
    if (groups.length && Number.isSafeInteger(sample?.time) && sample.nodes &&
        typeof sample.nodes==='object' && !Array.isArray(sample.nodes)) {
      let low=100, high=0
      for (const group of groups) {
        const pct=sample.nodes[group.node]
        if (!Number.isFinite(pct) || pct<0 || pct>100) return drain()
        group.cpu=pct
        low=Math.min(low,pct)
        high=Math.max(high,pct)
      }
      if (high>=85 && low<80 && high-low>=15) {
        for (const group of groups) {
          const shed = group.cpu>=85 && group.cpu-low>=15
          group.cap = shed ? Math.ceil(ceiling*(group.cpu-low>=30 ? .5 : .75)) : ceiling
        }
        cpu=sample.time
      }
    }
    drain()
  }

  function useCpu() {
    if (cpu===null) return false
    const age=Date.now()-cpu
    if (age<0 || age>30000) {
      cpu=null
      return false
    }
    // A cold, withdrawn or overloaded peer cannot absorb extra traffic.
    for (const group of groups)
      for (const p of group.members)
        if (!p.ready || p.limit<ceiling || p.slow) return false
    return true
  }

  function chooseCpu() {
    let best, bestUsed=0, bestSlots=0
    for (const group of groups) {
      const slots=group.cap*group.members.length
      let used=0
      for (const p of group.members) used+=p.active
      if (used>=slots) continue
      const pod=leastBusy(group.members)
      if (!pod) continue
      const delta=used*bestSlots-bestUsed*slots
      if (!best || delta<0 || (delta===0 && (group.cpu<best.cpu ||
          (group.cpu===best.cpu && pod.lastSent<best.best.lastSent)))) {
        best=group
        best.best=pod
        bestSlots=slots
        bestUsed=used
      }
    }
    return best?.best
  }

  function choose(wait=0) {
    if (wait<spillMs && useCpu()) return chooseCpu()
    if (!groups.length) return leastBusy(pods.values())
    let anchor, peer
    for (const group of groups) {
      group.best = leastBusy(group.members)
      if (!group.best) continue
      group.used = group.slots = 0
      group.warm = true
      for (const p of group.members) {
        if (!p.ready || p.limit<ceiling || p.slow) group.warm=false
        if (p.ready) {
          group.used+=p.active
          group.slots+=p.limit
        }
      }
      if (group.node===offloadNode) anchor=group
      else if (!peer || group.used*peer.slots<peer.used*group.slots ||
          (group.used*peer.slots===peer.used*group.slots && group.best.lastSent<peer.best.lastSent))
        peer=group
    }
    if (!anchor || !peer) return (anchor || peer)?.best
    const delta=peer.used*anchor.slots-anchor.used*peer.slots
    if (delta!==0) return delta<0 ? peer.best : anchor.best
    if (!peer.warm || !anchor.warm || peer.slots<anchor.slots)
      return leastBusy(pods.values())
    // Three out of five ties, not a strict preference that starves the
    // local node at low concurrency.
    tie=(tie+3)%5
    return tie<3 ? peer.best : anchor.best
  }

  function lease(pod,at) {
    const start = performance.now()
    const waited = start-at
    pod.queueMs += waited
    pod.maxQueueMs = Math.max(pod.maxQueueMs,waited)
    counters.maxQueueMs = Math.max(counters.maxQueueMs,Math.round(waited))
    pod.lastSent = ++counters.dispatched
    pod.sent++
    pod.active++
    pod.peak = Math.max(pod.peak,pod.active)
    let released = false
    return {host:pod.ip,port,agent:pod.agent,release(status,elapsedMs) {
      if (released) return
      released = true
      const ms = Number.isFinite(elapsedMs) && elapsedMs>=0 ? elapsedMs : performance.now()-start
      pod.active--
      pod.completed++
      pod.totalMs += ms
      pod.maxMs = Math.max(pod.maxMs,ms)
      if (!status) counters.transportErrors++
      if (status===504) counters.upstream504++
      if (pods.get(pod.ip)!==pod) {
        if (!pod.active) pod.agent.destroy()
        return
      }
      // A lone long transaction or slow download is not a saturation
      // signal. Three consecutive slow responses shed one slot. Back off
      // immediately on actual overload and ramp back after clean windows.
      if (status!==499) {
        const overloaded = !status || [429,503,504].includes(status)
        pod.slow = ms>=250 ? pod.slow+1 : 0
        if (overloaded || pod.slow>=3) {
          if (pod.limit>1) counters.reductions++
          pod.limit = Math.max(1,overloaded ? Math.floor(pod.limit/2) : pod.limit-1)
          pod.good = pod.slow = 0
        } else if (status>=400 || pod.slow) {
          pod.good = 0
        } else if (pod.ready && pod.limit<ceiling && ++pod.good>=pod.limit) {
          // One HTTP slot above pool size overlaps protocol/response work.
          // The PostgreSQL connection budget itself never changes.
          pod.limit++
          pod.good = 0
        }
        if (!status) {
          pod.ready = false
          probe(pod)
        }
      }
      drain()
    }}
  }

  // FIFO arrivals share a deadline interval. Only the earliest wake-up
  // needs a timer. If that job leaves early, recheck the new head on wake.
  function schedule(head,age=0) {
    // The new head's soft deadline may precede the old hard deadline.
    const deadline=age<spillMs ? spillMs : maxWaitMs
    const at=head.at+deadline
    if (wake && wakeAt<=at) return
    if (wake) clearTimeout(wake)
    wakeAt=at
    wake=setTimeout(expire,Math.ceil(deadline-age))
  }

  function expire() {
    wake = null
    drain()
  }

  function drain() {
    while (queue.size) {
      const job = queue.values().next().value
      const age=performance.now()-job.at
      if (age>=maxWaitMs) {
        job.remove('expired')
        continue
      }
      const pod = choose(age)
      if (!pod) return schedule(job,age)
      job.remove(null,lease(pod,job.at))
    }
  }

  function acquire(signal) {
    if (signal?.aborted) {
      counters.cancelled++
      return Promise.resolve(null)
    }
    if (closed || queue.size>=maxQueue) {
      counters.rejected++
      return Promise.resolve(null)
    }
    const at = performance.now()
    const pod = !queue.size && choose()
    if (pod) return Promise.resolve(lease(pod,at))
    return new Promise(resolve=>{
      const job = {at,remove(reason,value=null) {
        if (!queue.delete(job)) return
        if (!queue.size && wake) {
          clearTimeout(wake)
          wake = null
        }
        signal?.removeEventListener('abort',cancel)
        if (reason) counters[reason]++
        resolve(value)
      }}
      const cancel = ()=>job.remove('cancelled')
      queue.add(job)
      if (!wake) schedule(job)
      counters.queuePeak = Math.max(counters.queuePeak,queue.size)
      signal?.addEventListener('abort',cancel,{once:true})
    })
  }

  function update(ips, nodes=new Map()) {
    if (!Array.isArray(ips) || !ips.every(isIPv4)) throw Error('invalid pod IP')
    if (closed) return
    for (const [ip,pod] of pods) {
      if (ips.includes(ip)) continue
      pods.delete(ip)
      clearTimeout(pod.retry)
      pod.probe?.destroy()
      if (!pod.active) pod.agent.destroy()
    }
    for (const ip of ips) {
      if (pods.has(ip)) continue
      const pod = {ip,ready:false,active:0,peak:0,limit:1,good:0,slow:0,lastSent:0,sent:0,completed:0,
        totalMs:0,maxMs:0,queueMs:0,maxQueueMs:0,backoff:250,
        agent:new http.Agent({keepAlive:true,maxSockets:ceiling,maxFreeSockets:ceiling,timeout:4000})}
      pods.set(ip,pod)
      probe(pod)
    }
    cpu=null
    const topology=new Map()
    for (const pod of pods.values()) {
      const value=nodes.get(pod.ip)
      pod.node=validNode(value) ? value : null
      if (!topology.has(pod.node)) topology.set(pod.node,{node:pod.node,members:[]})
      topology.get(pod.node).members.push(pod)
    }
    groups=offloadNode && topology.has(offloadNode) && topology.size>1 && !topology.has(null)
      ? [...topology.values()] : []
    drain()
  }

  function close() {
    update([])
    closed = true
    while (queue.size) queue.values().next().value.remove('rejected')
  }

  function stats() {
    const cpuPolicy=useCpu() ? {time:cpu,nodes:groups.map(g=>({
      node:g.node,pct:g.cpu,slots:g.cap*g.members.length
    }))} : null
    return {...counters, cpuPolicy, offloadNode:groups.length?offloadNode:null, queued:queue.size, pods:Array.from(pods.values(),p=>({
      ip:p.ip, node:p.node, ready:p.ready, active:p.active, peak:p.peak, limit:p.limit, sent:p.sent, completed:p.completed,
      avgMs:p.totalMs/Math.max(1,p.completed), maxMs:p.maxMs,
      avgQueueMs:p.queueMs/Math.max(1,p.sent), maxQueueMs:p.maxQueueMs
    }))}
  }

  update(endpoints)
  return {acquire,update,updateCpu,close,stats}
}

module.exports={createDispatcher}
