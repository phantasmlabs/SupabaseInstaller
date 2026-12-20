// Shop benchmark only. Pin the Manager service, never accept arbitrary pod hosts.
'use strict'
const {execFile} = require('node:child_process')
const {isIPv4} = require('node:net')
const {performance} = require('node:perf_hooks')

function check(ok) {
  if (!ok) throw new Error('invalid project REST topology')
}

function privateIP(ip) {
  return isIPv4(ip) && /^(10\.|172\.(1[6-9]|2\d|3[01])\.|192\.168\.)/.test(ip)
}

function snapshot(items, namespace, service, pinned) {
  const services = items.filter(i=>i.kind==='Service' && i.metadata.name===service)
  check(services.length===1)
  const {metadata:m, spec} = services[0]
  const owner = m.annotations?.['supabase-manager.io/elastic-install']
  check(m.namespace===namespace && m.uid && !m.deletionTimestamp && owner &&
    spec.type==='ClusterIP' && !spec.publishNotReadyAddresses &&
    spec.selector['app.kubernetes.io/instance']===service.slice(0,-5) &&
    spec.selector['app.kubernetes.io/component']==='rest' &&
    spec.selector['app.kubernetes.io/managed-by']==='supabase-manager' &&
    spec.ports.some(p=>p.name==='http' && p.port===3000 && p.protocol==='TCP'))
  if (pinned) check(pinned.uid===m.uid && pinned.owner===owner)
  const ips = new Map()
  for (const slice of items) {
    const meta = slice.metadata
    if (slice.kind!=='EndpointSlice' || slice.addressType!=='IPv4' || meta.deletionTimestamp ||
        meta.labels?.['kubernetes.io/service-name']!==service) continue
    const owners = meta.ownerReferences.filter(o=>o.controller)
    check(meta.namespace===namespace && owners.length===1 && owners[0].kind==='Service' &&
      owners[0].name===service && owners[0].uid===m.uid &&
      meta.labels['endpointslice.kubernetes.io/managed-by']==='endpointslice-controller.k8s.io')
    for (const {conditions:c,targetRef:pod,addresses} of slice.endpoints) {
      if (c?.ready!==true || c.terminating || c.serving===false) continue
      check(slice.ports.some(p=>p.name==='http' && p.protocol==='TCP' && p.port===3000))
      check(pod.kind==='Pod' && pod.namespace===namespace && pod.uid &&
        pod.name.startsWith(service+'-') && addresses.length===1 && privateIP(addresses[0]))
      const ip = addresses[0]
      check(!ips.has(ip) || ips.get(ip)===pod.uid)
      ips.set(ip,pod.uid)
    }
  }
  return {uid:m.uid,owner,ips:[...ips.keys()].sort()}
}

// One bounded process at a time. Transient API failures cannot extend the lease.
function watchEndpoints(namespace,service,callback,{run=execFile,interval=3000,lease=8500}={}) {
  const dns = /^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$/
  check(dns.test(namespace) && dns.test(service) && service.endsWith('-rest'))
  const start = performance.now()
  let closed=false, timer, expiry, child, pinned, last
  function emit(ips) {
    const key = ips.join(',')
    if (!closed && last!==key) {
      last = key
      callback(ips,Math.round(performance.now()-start))
    }
  }
  function poll() {
    child = run('k3s',['kubectl','-n',namespace,'get','services,endpointslices.discovery.k8s.io',
      '--request-timeout=2s','-o','json'],{timeout:3500,maxBuffer:4*1024*1024},(err,body)=>{
      if (closed) return
      child = null
      timer = setTimeout(poll,interval)
      if (err) {
        if (!pinned) emit([])
        return
      }
      clearTimeout(expiry)
      try {
        pinned = snapshot(JSON.parse(body).items,namespace,service,pinned)
      } catch {
        emit([])
        return
      }
      expiry = setTimeout(()=>emit([]),lease)
      emit(pinned.ips)
    })
  }
  poll()
  return ()=>{
    closed=true
    clearTimeout(timer)
    clearTimeout(expiry)
    child?.kill()
  }
}
module.exports = {watchEndpoints,snapshot}
