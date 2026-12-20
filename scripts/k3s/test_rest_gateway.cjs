'use strict'
const {test}=require('node:test')
const assert=require('node:assert/strict')
const {discover}=require('./rest_gateway.cjs')
const config={namespace:'sbi-demo',service:'demo-rest',uid:'svc',operation:'op'}
const ports=[{name:'http',protocol:'TCP',port:3000}]
const svc={kind:'Service',metadata:{namespace:config.namespace,name:config.service,uid:'svc',
  annotations:{'supabase-manager.io/elastic-install':'op'}},spec:{ports,type:'ClusterIP',selector:{
    'app.kubernetes.io/instance':'demo','app.kubernetes.io/component':'rest','app.kubernetes.io/managed-by':'supabase-manager'}}}
const slice={addressType:'IPv4',ports,metadata:{namespace:config.namespace,
  labels:{'kubernetes.io/service-name':config.service,'endpointslice.kubernetes.io/managed-by':'endpointslice-controller.k8s.io'},
  ownerReferences:[{controller:true,kind:'Service',uid:'svc',name:config.service}]},
  endpoints:[{addresses:['10.42.0.7'],conditions:{ready:true},
    targetRef:{kind:'Pod',name:'demo-rest-x',namespace:config.namespace,uid:'pod'}}]}
test('typed EndpointSliceList without item kinds, fail closed on service replacement',async()=>{
  const events=[]
  await new Promise(resolve=>{
    const stop=discover(config,ips=>{
      events.push(ips)
      if(events.length===2){stop();resolve()}
    },async path=>path.includes('/services/')?(events.length?{...svc,metadata:{...svc.metadata,uid:'new'}}:svc):
      {kind:'EndpointSliceList',items:[slice]}, {interval:5,lease:1000})
  })
  assert.deepEqual(events,[['10.42.0.7'],[]])
})

test('discovery supplies node hints without adding unready peers',async()=>{
  const endpoint={...slice.endpoints[0],nodeName:'node-a'}
  const page={kind:'EndpointSliceList',items:[{...slice,endpoints:[
    endpoint,{...endpoint,conditions:{ready:false},nodeName:'node-b'}]}]}
  const result=await new Promise(resolve=>{
    const stop=discover(config,(ips,nodes)=>{stop();resolve([ips,[...nodes]])},
      async path=>path.includes('/services/')?svc:page)
  })
  assert.deepEqual(result,[['10.42.0.7'],[['10.42.0.7','node-a']]])
})

test('CPU snapshot is optional, bounded and never follows symbolic links',t=>{
  const fs=require('node:fs')
  const {cpuSnapshot}=require('./rest_gateway.cjs')
  const dir=fs.mkdtempSync(require('node:path').join(require('node:os').tmpdir(),'sbi-rest-'))
  t.after(()=>fs.rmSync(dir,{recursive:true,force:true}))
  const file=dir+'/node-cpu.json'
  assert.equal(cpuSnapshot(dir),null)
  fs.writeFileSync(file,'{')
  assert.equal(cpuSnapshot(dir),null)
  fs.writeFileSync(file,' '.repeat(65536)+'{}')
  assert.equal(cpuSnapshot(dir),null)
  fs.writeFileSync(file,'{"time":10,"nodes":{"a":91}}')
  assert.deepEqual(cpuSnapshot(dir),{time:10,nodes:{a:91}})
  fs.renameSync(file,file+'.bak')
  fs.symlinkSync(file+'.bak',file)
  assert.equal(cpuSnapshot(dir),null)
})
