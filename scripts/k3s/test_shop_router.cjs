'use strict'
const {test}=require('node:test')
const http=require('node:http')
const assert=require('node:assert/strict')
const {createRouter}=require('./shop_router.cjs')
const ip='127.0.0.1'
const path='/rpc/sbi_shop_test'
async function fixture(t,handle,options={}) {
  const calls=[]
  const server=http.createServer(async(req,res)=>{
    let body=''
    for await (const part of req) body+=part
    const item={...JSON.parse(body),auth:req.headers.authorization}
    calls.push(item)
    handle(item,res)
  })
  await new Promise((resolve,reject)=>server.once('error',reject).listen(0,ip,resolve))
  const api=createRouter({path,endpoints:[ip],port:server.address().port,...options})
  t.after(()=>{api.close();server.close();server.closeAllConnections()})
  return {api,calls}
}
test('single probe, dynamic pool ceiling and forwarded bearer per request',async t=>{
  const {api,calls}=await fixture(t,(_,res)=>setTimeout(()=>res.end('1'),4))
  const jobs=Array.from({length:64},(_,i)=>api.rpc('Bearer '+i,2,i+1))
  assert.ok((await Promise.all(jobs)).every(([code])=>code===200))
  assert.deepEqual(calls[0],{op:3,auth:'Bearer 0',sku:1})
  assert.equal(calls.length,65)
  for (const {auth,op,sku} of calls.slice(1)) {
    assert.equal(auth,'Bearer '+(sku-1))
    assert.equal(op,2)
  }
  api.update([ip,ip])
  assert.equal(api.stats().pods[0].peak,4)
  assert.equal(api.stats().probes,1)
  assert.equal(api.stats().dispatched,64)
  assert.equal(JSON.stringify(api.stats()).includes('Bearer'),false)
})
test('bounded admission rejects queued writes without dispatch',async t=>{
  const {api,calls}=await fixture(t,(_,res)=>res.end('1'),{endpoints:[],maxQueue:1,maxWaitMs:30})
  const pending=api.rpc('buyer',2,5)
  assert.equal((await api.rpc('buyer',2,6))[0],503)
  assert.equal((await pending)[0],503)
  api.update([ip])
  const next=await api.rpc('buyer',2,7)
  assert.equal(next[0],200)
  assert.equal(api.stats().expired,1)
  assert.equal(api.stats().rejected,1)
  assert.deepEqual(calls.map(c=>c.sku),[7,7])
})
test('withdrawal waits for active order, next requests use reintroduced pod after new probe',async t=>{
  let release
  const held=new Promise(resolve=>{release=resolve})
  const {api,calls}=await fixture(t,({op,sku},res)=>{
    if (op===2 && sku===1) release(res)
    else res.end('1')
  })
  const first=api.rpc('x',2,1)
  const res=await held
  api.update([])
  const second=api.rpc('y',2,2)
  res.end('1')
  assert.equal((await first)[0],200)
  api.update([ip])
  assert.equal((await second)[0],200)
  assert.deepEqual(calls.map(c=>c.op),[3,2,3,2])
})
test('acquisition failure lowers limit, connection loss never retries order',async t=>{
  const {api,calls}=await fixture(t,({op,sku},res)=>{
    if (op===2 && sku===11) res.writeHead(504).end('{"code":"PGRST003"}')
    else if (op===2) res.destroy()
    else res.end('1')
  })
  for (let i=0;i<6;i++) await api.rpc('x',1,1)
  assert.equal(api.stats().pods[0].limit,4)
  assert.equal((await api.rpc('x',2,11))[0],504)
  assert.equal(api.stats().pods[0].limit,2)
  assert.equal(api.stats().poolTimeouts,1)
  assert.equal((await api.rpc('x',2,12))[0],502)
  assert.deepEqual(calls.filter(c=>c.op===2).map(c=>c.sku),[11,12])
})
test('failed preheat never receives a queued write',async t=>{
  const {api,calls}=await fixture(t,(_,res)=>res.writeHead(503).end('{}'),{maxWaitMs:80})
  assert.throws(()=>api.update(['invalid']))
  assert.equal((await api.rpc('x',2,3))[0],503)
  assert.deepEqual(calls.map(c=>c.op),[3])
  api.close()
  assert.equal((await api.rpc('x',2,3))[0],503)
})
