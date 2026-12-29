'use strict'
const {test}=require('node:test')
const assert=require('node:assert/strict')
const http=require('node:http')
const {createDispatcher}=require('./rest_dispatch.cjs')
const ip='127.0.0.1'
async function fixture(t,opts={},status=200) {
  const calls=[]
  const server=http.createServer((req,res)=>{
    calls.push([req.method,req.url,req.headers.authorization])
    res.writeHead(status).end()
  })
  await new Promise((resolve,reject)=>server.once('error',reject).listen(0,ip,resolve))
  const api=createDispatcher({endpoints:[ip],readyPort:server.address().port,...opts})
  t.after(()=>{api.close();server.close()})
  return {api,calls}
}

test('admin probe has no bearer, 64 concurrent requests ramp to pool + 1 and release once',async t=>{
  const {api,calls}=await fixture(t)
  const acquired=[]
  await Promise.all(Array.from({length:64},async(_,i)=>{
    const lease=await api.acquire()
    assert.ok(lease)
    acquired.push(i)
    await new Promise(r=>setImmediate(r))
    lease.release(200,10)
    lease.release(0,0)
  }))
  assert.deepEqual(acquired,Array.from({length:64},(_,i)=>i))
  assert.deepEqual(calls,[['GET','/ready',undefined]])
  const s=api.stats()
  assert.equal(s.pods[0].peak,5)
  assert.equal(s.pods[0].avgMs,10)
  assert.equal(s.pods[0].sent,64)
  assert.equal(s.pods[0].completed,64)
  assert.equal(s.transportErrors,0)
  assert.equal(s.queued,0)
})

test('single slow response does not halve capacity, repeated delays and overload back off',async t=>{
  const {api}=await fixture(t)
  const limit=()=>api.stats().pods[0].limit
  for (let i=0;i<10;i++) (await api.acquire()).release(200,5)
  assert.equal(limit(),5)
  ;(await api.acquire()).release(200,500)
  assert.equal(limit(),5)
  ;(await api.acquire()).release(200,8)
  for(let i=0;i<3;i++) (await api.acquire()).release(200,280)
  assert.equal(limit(),4)
  ;(await api.acquire()).release(504,2200)
  assert.equal(limit(),2)
  assert.equal(api.stats().upstream504,1)
  assert.equal(api.stats().reductions,2)
  assert.equal(api.stats().pods[0].maxMs,2200)
})

test('queue capacity, cancellation, deadlines and shutdown leave no undispatched leases',async t=>{
  const {api}=await fixture(t,{poolSize:1,headroom:0,maxWaitMs:100,maxQueue:1})
  const first=await api.acquire()
  const controller=new AbortController()
  const waiting=api.acquire(controller.signal)
  assert.equal(await api.acquire(),null)
  controller.abort()
  assert.equal(await waiting,null)
  assert.equal(await api.acquire(),null)
  const last=api.acquire()
  api.close()
  first.release(200)
  assert.equal(await last,null)
  const s=api.stats()
  assert.equal(s.cancelled,1)
  assert.equal(s.expired,1)
  assert.equal(s.rejected,2)
  assert.equal(s.dispatched,1)
})

test('endpoint withdrawal drains active requests and reintroduction probes afresh',async t=>{
  const {api,calls}=await fixture(t)
  const first=await api.acquire()
  api.update([])
  const next=api.acquire()
  api.update([ip])
  const second=await next
  assert.notEqual(first.agent,second.agent)
  first.release(0)
  second.release(200)
  assert.equal(calls.length,2)
  assert.equal(api.stats().pods[0].active,0)
  assert.equal(api.stats().pods[0].ready,true)
  const third=await api.acquire()
  third.release(0)
  const fourth=await api.acquire()
  fourth.release(200)
  assert.equal(calls.length,3)
  assert.equal(api.stats().dispatched,4)
})

test('failed admin readiness never admits traffic',async t=>{
  const {api}=await fixture(t,{maxWaitMs:100},503)
  assert.equal(await api.acquire(),null)
  assert.equal(api.stats().probeErrors,1)
  assert.equal(api.stats().dispatched,0)
})

test('no unbounded HTTP headroom or queue',()=>{
  for(const options of [{headroom:2},{poolSize:0},{poolSize:65},{maxWaitMs:1e30},{maxQueue:Infinity},{readyPort:-1}]){
    assert.throws(()=>createDispatcher(options))
  }
})

function mockReadiness(t){
  // A second loopback alias is not portable on macOS. Mock only /ready.
  const {EventEmitter}=require('node:events')
  t.mock.method(http,'get',(options,respond)=>{
    assert.equal(options.path,'/ready')
    const req=new EventEmitter()
    queueMicrotask(()=>{
      const res=Object.assign(new EventEmitter(),{complete:true,statusCode:200,resume(){}})
      respond(res)
      res.emit('end')
      req.emit('close')
    })
    return req
  })
}

test('32 simultaneous requests use both healthy pods, normalized by available slots',async t=>{
  mockReadiness(t)
  const api=createDispatcher({endpoints:['10.42.0.1','10.42.1.1']})
  t.after(()=>api.close())
  await new Promise(r=>setImmediate(r))
  const jobs=Array.from({length:32},async()=>{
    const lease=await api.acquire()
    await new Promise(r=>setImmediate(r))
    lease.release(200,5)
  })
  await Promise.all(jobs)
  const {pods}=api.stats()
  assert.equal(pods.length,2)
  assert.deepEqual(pods.map(p=>p.peak),[5,5])
  assert.ok(Math.abs(pods[0].sent-pods[1].sent)<=2,JSON.stringify(pods))
})

test('quiet traffic stays balanced immediately after adding a warm pod',async t=>{
  mockReadiness(t)
  const api=createDispatcher({endpoints:[ip],headroom:0})
  t.after(()=>api.close())
  for(let i=0;i<100;i++) (await api.acquire()).release(200,5)
  api.update([ip,'10.42.1.1'])
  await new Promise(r=>setImmediate(r))
  for(let i=0;i<10;i++) (await api.acquire()).release(200,5)
  assert.deepEqual(api.stats().pods.map(p=>p.sent),[105,5])
})

test('cancelling the head retains FIFO and later deadlines',async t=>{
  const {api}=await fixture(t,{poolSize:1,headroom:0,maxWaitMs:150})
  const held=await api.acquire()
  const abort=new AbortController()
  const head=api.acquire(abort.signal)
  await new Promise(r=>setTimeout(r,40))
  const start=performance.now()
  const later=api.acquire()
  const tail=api.acquire()
  abort.abort()
  assert.equal(await head,null)
  held.release(200,5)
  const second=await later
  assert.ok(second)
  assert.equal(await tail,null)
  assert.ok(performance.now()-start>=149)
  second.release(200,5)
  assert.equal(api.stats().cancelled,1)
  assert.equal(api.stats().expired,1)
  assert.equal(api.stats().queued,0)
})

test('offload prefers an equally idle warm peer, spills over and respects backoff',async t=>{
  mockReadiness(t)
  const ips=[ip,'10.42.1.1']
  const api=createDispatcher({poolSize:4,headroom:0,offloadNode:'db-a'})
  t.after(()=>api.close())
  api.update(ips,new Map([[ip,'db-a'],[ips[1],'mixed-b']]))
  for(let i=0;i<12;i++) (await api.acquire()).release(200,5)
  const start=api.stats().pods.map(p=>p.sent)
  for(let i=0;i<50;i++) (await api.acquire()).release(200,5)
  assert.deepEqual(api.stats().pods.map((p,i)=>p.sent-start[i]),[20,30])
  const jobs=await Promise.all(Array.from({length:8},()=>api.acquire()))
  assert.deepEqual(api.stats().pods.map(p=>p.active),[4,4])
  const slow=jobs.find(j=>j.host===ips[1])
  for(const j of jobs) if (j!==slow) j.release(200,5)
  slow.release(503,2)
  assert.deepEqual(api.stats().pods.map(p=>p.limit),[4,2])
  const next=await Promise.all(Array.from({length:6},()=>api.acquire()))
  assert.deepEqual(api.stats().pods.map(p=>p.active),[4,2])
  for(const j of next) j.release(200,5)
  api.update(ips,new Map([[ip,'db-a']]))
  assert.equal(api.stats().offloadNode,null)
  api.update([ip],new Map([[ip,'db-a']]))
  const only=await api.acquire()
  assert.equal(only.host,ip)
  only.release(200,5)
})

test('offload opt-in validates node name and leaves default routing unchanged',async t=>{
  assert.throws(()=>createDispatcher({offloadNode:'db a'}))
  mockReadiness(t)
  const api=createDispatcher({headroom:0})
  t.after(()=>api.close())
  api.update([ip,'10.42.1.1'],new Map([[ip,'db-a'],['10.42.1.1','mixed-b']]))
  for(let i=0;i<50;i++) (await api.acquire()).release(200,1)
  assert.deepEqual(api.stats().pods.map(p=>p.sent),[25,25])
  assert.equal(api.stats().offloadNode,null)
})

async function hotPair(t, options={}) {
  mockReadiness(t)
  const api=createDispatcher({poolSize:4,headroom:0,offloadNode:'a',...options})
  t.after(()=>api.close())
  api.update([ip,'10.42.1.1'],new Map([[ip,'a'],['10.42.1.1','b']]))
  for(let i=0;i<16;i++) (await api.acquire()).release(200,5)
  api.updateCpu({time:Date.now(),nodes:{a:97,b:54}})
  return api
}

test('hot node actually sheds slots under continuous backlog without increasing peer limit',async t=>{
  const api=await hotPair(t)
  const counts=api.stats().pods.map(p=>p.sent)
  await Promise.all(Array.from({length:60},async()=>{
    const l=await api.acquire()
    assert.ok(l)
    await new Promise(r=>setImmediate(r))
    l.release(200,10)
  }))
  assert.deepEqual(api.stats().pods.map((p,i)=>p.sent-counts[i]),[20,40])
  assert.deepEqual(api.stats().pods.map(p=>p.limit),[4,4])
  api.updateCpu({time:Date.now(),nodes:{a:52,b:96}})
  const held=await Promise.all(Array.from({length:6},()=>api.acquire()))
  assert.deepEqual(api.stats().pods.map(p=>p.active),[4,2])
  const queued=api.acquire()
  assert.equal(api.stats().queued,1)
  api.updateCpu(null)
  held.push(await queued,await api.acquire())
  assert.deepEqual(api.stats().pods.map(p=>p.active),[4,4])
  held.forEach(l=>l.release(200,1))
})

test('stale, incomplete, invalid, small gap or hot peers revert to ordinary balancing',async t=>{
  const api=await hotPair(t)
  assert.deepEqual(api.stats().cpuPolicy.nodes.map(n=>n.slots),[2,4])
  const time=Date.now(), nodes={a:99,b:42}
  for(const sample of [{time:time-31000,nodes},{time:time+5000,nodes},null,{time}, ...[
    {a:95},{a:99,b:82},{a:88,b:76},{a:84,b:42},{a:101,b:50},{a:95,b:-1},{a:'99',b:52}
  ].map(nodes=>({time,nodes}))]) {
    api.updateCpu(sample)
    assert.equal(api.stats().cpuPolicy,null)
  }
  api.updateCpu({time,nodes:{a:95,b:76}})
  assert.deepEqual(api.stats().cpuPolicy.nodes.map(n=>n.slots),[3,4])
  ;(await api.acquire()).release(503,10)
  assert.equal(api.stats().cpuPolicy,null)
  api.update([ip],new Map([[ip,'a']]))
  api.updateCpu({time,nodes})
  assert.equal(api.stats().cpuPolicy,null)
})

test('queued work can spill into reserved capacity before deadline even if peer stalls',async t=>{
  const api=await hotPair(t,{maxWaitMs:300})
  const held=await Promise.all(Array.from({length:6},()=>api.acquire()))
  const waiting=api.acquire()
  assert.equal(api.stats().queued,1)
  const spill=await waiting
  assert.equal(spill.host,ip)
  assert.equal(api.stats().expired,0)
  for (const l of [...held,spill]) l.release(200,10)
})

test('a new head may spill earlier than the old hard deadline',async t=>{
  const api=await hotPair(t,{maxWaitMs:600})
  const held=await Promise.all(Array.from({length:8},()=>api.acquire()))
  const head=api.acquire()
  await new Promise(r=>setTimeout(r,240))
  const started=performance.now()
  const next=api.acquire()
  const hot=held.filter(l=>l.host===ip)
  hot[0].release(200,10)
  hot[1].release(200,10)
  const a=await head,b=await next
  assert.ok(a && b)
  assert.ok(performance.now()-started<340)
  for(const l of [...held,a,b]) l.release(200,10)
})
