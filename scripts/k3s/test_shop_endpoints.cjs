'use strict'
const {test} = require('node:test')
const assert = require('node:assert/strict')
const {watchEndpoints,snapshot} = require('./shop_endpoints.cjs')

const namespace='sbi-demo', service='demo-rest'
const ports=[{port:3000,protocol:'TCP',name:'http'}]
function pod(n) {
  return {targetRef:{kind:'Pod',namespace,name:service+'-'+n,uid:'pod'+n},
    addresses:['10.42.1.'+n],conditions:{ready:true}}
}
function fixture() {
  return [
    {kind:'Service',metadata:{namespace,name:service,uid:'svc',
      annotations:{'supabase-manager.io/elastic-install':'op'}},
      spec:{type:'ClusterIP',ports,selector:{'app.kubernetes.io/instance':'demo',
        'app.kubernetes.io/component':'rest','app.kubernetes.io/managed-by':'supabase-manager'}}},
    {kind:'EndpointSlice',addressType:'IPv4',ports,endpoints:[pod(1),pod(2)],
      metadata:{namespace,ownerReferences:[{controller:true,name:service,kind:'Service',uid:'svc'}],
        labels:{'kubernetes.io/service-name':service,
          'endpointslice.kubernetes.io/managed-by':'endpointslice-controller.k8s.io'}}}
  ]
}

test('scale up, de-duplicate overlapping slices, drain and remove unready endpoints',()=>{
  const items=fixture()
  const first=snapshot(items,namespace,service)
  assert.deepEqual(first.ips,['10.42.1.1','10.42.1.2'])
  items.push({...items[1],endpoints:[pod(2),pod(3)]})
  assert.deepEqual(snapshot(items,namespace,service,first).ips,[...first.ips,'10.42.1.3'])
  items[1].endpoints[0].conditions.terminating=true
  items[1].endpoints[1].conditions.ready=false
  items[2].endpoints[0].conditions.serving=false
  assert.deepEqual(snapshot(items,namespace,service,first).ips,['10.42.1.3'])
})

test('reject replacement, wrong service, namespace, port, unmanaged slices and unsafe destinations',()=>{
  const first=snapshot(fixture(),namespace,service)
  for (const alter of [
    (s,e)=>s.metadata.uid=e.metadata.ownerReferences[0].uid='replacement',
    s=>s.metadata.annotations['supabase-manager.io/elastic-install']='changed',
    s=>s.spec.selector['app.kubernetes.io/instance']='other',
    (s,e)=>e.metadata.ownerReferences[0].uid='wrong',
    (s,e)=>e.ports=[],
    (s,e)=>delete e.metadata.labels['endpointslice.kubernetes.io/managed-by'],
    (s,e)=>e.endpoints[0].targetRef.namespace='other',
    (s,e)=>e.endpoints[0].targetRef.name='other-worker',
    (s,e)=>e.endpoints[0].addresses=['10.42.1.2'],
    ...['127.0.0.1','host','169.254.169.254','8.8.8.8','172.32.1.9'].map(ip=>
      (s,e)=>e.endpoints[0].addresses=[ip])
  ]) {
    const items=fixture()
    alter(...items)
    assert.throws(()=>snapshot(items,namespace,service,first))
  }
})

test('stale snapshots expire during API failure and stop suppresses later events',async()=>{
  let n=0,stop
  const changes=[]
  const run=(file,args,opts,cb)=>{
    assert.equal(file,'k3s')
    assert.ok(args.includes(namespace))
    if (n++===0) setImmediate(()=>cb(null,JSON.stringify({items:fixture()})))
    else setImmediate(()=>cb(Error('unavailable')))
    return {kill(){}}
  }
  await new Promise(resolve=>{
    stop=watchEndpoints(namespace,service,(ips,time)=>{
      changes.push([ips.length,time])
      if (!ips.length) { stop();resolve() }
    },{run,interval:2,lease:20})
  })
  assert.deepEqual(changes.map(x=>x[0]),[2,0])
  assert.ok(changes[1][1]>=changes[0][1])
  assert.throws(()=>watchEndpoints('--all-namespaces',service,()=>{}))
})
