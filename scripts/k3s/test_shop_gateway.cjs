'use strict'
const {gateway}=require('./shop_gateway.cjs')
const {test}=require('node:test')
const assert=require('node:assert/strict')
const version='{12,13,14,15,16}'
function setup(rpc,reader) {
  return gateway('catalog',rpc,reader,{versionJoined:0,replicaStatements:0})
}
test('only identical bearer and page before dispatch share a primary read',async()=>{
  const calls=[]
  const api=setup(async(auth,op,sku)=>{
    calls.push([auth,op,sku])
    return auth==='bad'?[401,'{}']:[200,JSON.stringify(version)]
  },async()=>({version,rows:Array(20).fill(9)}))
  const batch=await Promise.all([api.request('a',0,1),api.request('a',0,2001),
    api.request('b',0,1),api.request('bad',0,1),api.request('a',0,2)])
  assert.deepEqual(batch.map(x=>x[0]),[200,200,200,401,200])
  assert.deepEqual(calls,[['a',3,1],['b',3,1],['bad',3,1],['a',3,2]])
  assert.equal(api.stats().versionJoined,1)
  assert.equal((await api.request('bad',0,1))[0],401)
  await api.request('a',0,1)
  assert.equal(calls.length,6)
})
test('a second read after dispatch uses a new primary snapshot',async()=>{
  const pending=[]
  const api=setup(async()=>new Promise(resolve=>pending.push(resolve)), async()=>({version,rows:Array(20).fill(1)}))
  const one=api.request('a',0,1)
  await new Promise(resolve=>setImmediate(resolve))
  const two=api.request('a',0,1)
  await new Promise(resolve=>setImmediate(resolve))
  assert.equal(pending.length,2)
  pending[1]([401,'{}'])
  pending[0]([200,JSON.stringify(version)])
  assert.equal((await one)[0],200)
  assert.equal((await two)[0],401)
})
test('standby mismatch falls back with the original credential, orders never merge or retry',async()=>{
  const calls=[]
  const api=setup(async(auth,op,sku)=>{
    calls.push([auth,op,sku])
    if(op===2)throw Error('ambiguous')
    return [200, op===3?JSON.stringify(version):'fresh']
  },async()=>({version:'old',rows:Array(20).fill(2)}))
  assert.deepEqual(await api.request('buyer',0,17),[200,'fresh'])
  await Promise.all([api.request('buyer',1,17),api.request('buyer',1,17)])
  await assert.rejects(api.request('buyer',2,17),/ambiguous/)
  assert.deepEqual(calls,[3,0,1,1,2].map(op=>['buyer',op,17]))
})

test('64 simultaneous orders cross the warmed router once and invalidate the cached page',async t=>{
  const http=require('node:http')
  const {createRouter}=require('./shop_router.cjs')
  let stock=1000, probes=0, busy=0, peak=0
  const server=http.createServer(async(req,res)=>{
    let body=''
    for await(const chunk of req)body+=chunk
    const {op}=JSON.parse(body)
    if(req.headers.authorization!=='Bearer fixture') return res.writeHead(401).end('{}')
    if(op===3){
      probes++
      return res.end(JSON.stringify(String(stock)))
    }
    if(op!==2)return res.writeHead(400).end('{}')
    peak=Math.max(peak,++busy)
    const id=100000+1000-(--stock)
    setTimeout(()=>{busy--;res.end(String(id))},2)
  })
  await new Promise((resolve,reject)=>server.once('error',reject).listen(0,'127.0.0.1',resolve))
  const router=createRouter({path:'/rpc/sbi_shop_test',endpoints:['127.0.0.1'],port:server.address().port})
  t.after(()=>{router.close();server.close()})
  const api=setup(router.rpc,async()=>({version:String(stock),rows:Array(20).fill(stock)}))
  const call=op=>api.request('Bearer fixture',op,1)
  assert.equal(JSON.parse((await call(0))[1])[0],1000)
  const responses=await Promise.all(Array.from({length:64},()=>call(2)))
  assert.equal(new Set(responses.map(([status,body])=>{
    assert.equal(status,200)
    return JSON.parse(body)
  })).size,64)
  assert.equal(peak,4)
  assert.equal(JSON.parse((await call(0))[1])[0],936)
  assert.equal(probes,3)
  assert.equal(api.stats().invalidated,1)
  assert.equal(router.stats().expired,0)
})

test('mixed credentials on one page keep independent admission and fresh snapshots',async()=>{
  const calls=[]
  const api=setup((auth,op,sku)=>{
    calls.push([auth,op,sku])
    if(auth==='broken')throw Error('not admitted')
    return Promise.resolve(auth==='bad'?[401,'{}']:[200,JSON.stringify(version)])
  },async()=>({version,rows:Array(20).fill(9)}))
  const tokens=['a','bad','broken','b','a','broken','bad']
  const batch=await Promise.allSettled(tokens.map((auth,i)=>api.request(auth,0,1+i*2000)))
  assert.deepEqual(batch.map(x=>x.value?.[0]??x.reason.message),[200,401,'not admitted',200,200,'not admitted',401])
  assert.deepEqual(calls,[['a',3,1],['bad',3,2001],['broken',3,4001],['b',3,6001]])
  assert.equal(api.stats().versionJoined,3)
  await api.request('a',0,1)
  assert.equal(calls.length,5)
})

test('HTTPS fixture keeps independent headers and preserves split RPC bodies',async t=>{
  const http=require('node:http'),https=require('node:https')
  const {EventEmitter}=require('node:events')
  const {serve}=require('./shop_gateway.cjs')
  const sent=[]
  let handle
  t.mock.method(http,'createServer',fn=>{handle=fn;return {listen(){}}})
  t.mock.method(process,'on',(name,fn)=>{assert.equal(name,'SIGTERM')})
  t.mock.method(global,'setInterval',()=>({unref(){}}))
  t.mock.method(https,'request',(opt,cb)=>{
    sent.push(opt)
    const req=new EventEmitter()
    req.setTimeout=()=>req
    req.end=body=>{
      const response=new EventEmitter()
      response.statusCode=200
      cb(response)
      const {sku}=JSON.parse(body)
      setImmediate(()=>{
        if(sku!==3)response.emit('data',Buffer.from('10'))
        if(sku===1) {
          response.emit('data',Buffer.from('00'))
          response.emit('data',Buffer.from('01'))
        }
        response.emit('end')
      })
    }
    return req
  })
  const saved=process.env
  process.env={SBI_SHOP_HTTPS:'shop.test',SBI_SHOP_ANON:'anon'}
  try {serve(['local','local','sbi_shop_test','127.0.0.1','18761','plain'])}
  finally {process.env=saved}
  const call=sku=>new Promise(resolve=>{
    const body=JSON.stringify({op:2,sku})
    const req=Object.assign(new EventEmitter(),{url:'/rpc/sbi_shop_test',method:'POST',
      headers:{authorization:'Bearer '+sku,'content-length':body.length}})
    handle(req,{writeHead(){},end:result=>resolve(result.toString())})
    req.emit('data',Buffer.from(body))
    req.emit('end')
  })
  assert.deepEqual(await Promise.all([1,2,3].map(call)),['100001','10',''])
  assert.deepEqual(sent.map(opt=>opt.headers.authorization),['Bearer 1','Bearer 2','Bearer 3'])
  for(const opt of sent) {
    assert.equal(opt.headers.host,'shop.test')
    assert.equal(opt.headers.apikey,'anon')
    assert.equal(opt.servername,'shop.test')
    assert.equal(opt.path,'/rest/v1/rpc/sbi_shop_test')
  }
})

test('Mac adapter requires verified TLS and a trusted local reader, and only forwards to loopback',async t=>{
  const fs=require('node:fs'),path=require('node:path')
  const http=require('node:http'),https=require('node:https')
  const {EventEmitter}=require('node:events')
  const {serve}=require('./shop_gateway.cjs')
  const tmp=fs.mkdtempSync(path.join(require('node:os').tmpdir(),'shop-mac-'))
  const helper=path.join(tmp,'reader.sh')
  t.after(()=>fs.rmSync(tmp,{recursive:true,force:true}))
  fs.writeFileSync(helper,`#!/bin/sh
while read -r line; do
  case "$line" in
    "SET default_transaction_read_only=on;"*) ro=yes;;
    "PREPARE pages"*) prepared=yes;;
    "EXECUTE pages"*)
      test "$ro" = yes && test "$prepared" = yes && test -z "$SBI_SHOP_ANON" || exit 1
      echo '[1,{"version":"10","rows":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20]}]'
      exit 0;;
  esac
done
`,{mode:0o700})
  fs.symlinkSync(helper,helper+'.link')
  let handler
  const calls=[]
  t.mock.method(http,'createServer',fn=>{handler=fn;return {listen(){}}})
  t.mock.method(process,'on',()=>{})
  t.mock.method(global,'setInterval',()=>({unref(){}}))
  t.mock.method(https,'request',(opt,cb)=>{
    const req=new EventEmitter()
    req.setTimeout=()=>req
    req.end=body=>{
      calls.push([opt,JSON.parse(body)])
      const response=Object.assign(new EventEmitter(),{statusCode:200})
      cb(response)
      response.emit('data',Buffer.from('"10"'))
      response.emit('end')
    }
    return req
  })
  const saved=process.env
  const env={...saved,SBI_SHOP_MAC_READER:helper,SBI_SHOP_HTTPS:'shop.test',SBI_SHOP_ANON:'fixture'}
  function start(options={},port='38761') {
    process.env={...env,...options}
    try { serve(['local','local','sbi_shop_test','127.0.0.1',port,'catalog']) }
    finally {process.env=saved}
  }
  assert.throws(()=>start({SBI_SHOP_MAC_READER:helper+'.link'}),/untrusted reader/)
  assert.throws(()=>start({SBI_SHOP_MAC_READER:'helper.sh'}),/invalid Mac/)
  assert.throws(()=>start({SBI_SHOP_HTTPS:''}),/invalid Mac/)
  assert.throws(()=>start({NODE_TLS_REJECT_UNAUTHORIZED:'0'}),/invalid Mac/)
  assert.throws(()=>start({},'28761'),/invalid Mac/)
  fs.chmodSync(helper,0o720)
  assert.throws(()=>start(),/untrusted reader/)
  fs.chmodSync(helper,0o700)
  start()
  const value=await new Promise(resolve=>{
    const body=JSON.stringify({op:0,sku:1})
    const req=Object.assign(new EventEmitter(),{url:'/rpc/sbi_shop_test',method:'POST',
      headers:{authorization:'Bearer user','content-length':body.length}})
    handler(req,{writeHead(){},end:b=>resolve(b.toString())})
    req.emit('data',Buffer.from(body))
    req.emit('end')
  })
  assert.deepEqual(JSON.parse(value),Array.from({length:20},(_,i)=>i+1))
  assert.equal(calls.length,1)
  const [[opt,data]]=calls
  assert.deepEqual(data,{op:3,sku:1})
  assert.equal(opt.host,'127.0.0.1')
  assert.equal(opt.port,28761)
  assert.equal(opt.servername,'shop.test')
  assert.equal(opt.headers.host,'shop.test')
  assert.equal(opt.headers.apikey,'fixture')
  assert.equal(opt.headers.authorization,'Bearer user')
  assert.equal(opt.path,'/rest/v1/rpc/sbi_shop_test')
})
