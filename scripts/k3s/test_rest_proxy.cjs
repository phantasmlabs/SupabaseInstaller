'use strict'
const {test} = require('node:test')
const assert = require('node:assert/strict')
const http = require('node:http')
const {once} = require('node:events')
const {createProxy} = require('./rest_proxy.cjs')

async function fixture(t, handler, options, acquire) {
  const host = '127.0.0.1'
  const calls = [], releases = []
  const agent = new http.Agent({keepAlive:true})
  function shutdown(server) {
    server.close()
    server.closeAllConnections()
    agent.destroy()
  }
  const upstream = http.createServer((req, res) => {
    calls.push(req)
    handler(req, res)
  })
  upstream.listen(0,host)
  await once(upstream,'listening')
  t.after(()=>shutdown(upstream))
  const lease = {host,port:upstream.address().port,agent,release:(code,ms)=>releases.push([code,ms])}
  const proxy = createProxy({acquire:acquire || (async()=>lease)}, options)
  proxy.listen(0,host)
  await once(proxy,'listening')
  t.after(()=>shutdown(proxy))
  function open(overrides={}) {
    return http.request({host,port:proxy.address().port,path:'/rpc/order',method:'POST',...overrides})
  }
  async function send(overrides, body) {
    const req=open(overrides)
    const response=once(req,'response')
    req.end(body)
    const [res]=await response
    const parts=[]
    for await (const part of res) parts.push(part)
    return [res,Buffer.concat(parts)]
  }
  return {open,send,calls,releases}
}

test('streams PostgREST RPCs and returns exact bytes, metadata and cookies',async t=>{
  let uploaded
  const {send,calls,releases}=await fixture(t,async(req,res)=>{
    const chunks=[]
    for await (const c of req) chunks.push(c)
    uploaded=Buffer.concat(chunks)
    res.writeHead(206,{'set-cookie':['a=b','c=d'],'content-range':'0-1/7',
      'preference-applied':'count=exact', connection:'x-strip','x-strip':'hop'})
    res.write(uploaded.subarray(0,32))
    res.end(uploaded.subarray(32))
  })
  const path='/rpc/order?a=eq.%2F&select=x,y&x=gt.5&x=lt.9'
  const headers={host:'api.example',authorization:'Bearer demo',apikey:'demo',
    prefer:'count=exact',range:'0-1','content-profile':'shop','accept-profile':'shop',
    connection:'x-strip','x-strip':'hop','content-type':'application/octet-stream'}
  const data=Buffer.alloc(256*1024,222)
  const [res,body]=await send({path,headers},data)
  assert.deepEqual(body,data)
  assert.equal(calls[0].url,path)
  for(const key of ['host','authorization','apikey','prefer','range','content-profile','accept-profile'])
    assert.equal(calls[0].headers[key],headers[key])
  assert.equal(calls[0].headers['x-strip'],undefined)
  assert.equal(res.headers['x-strip'],undefined)
  assert.deepEqual(res.headers['set-cookie'],['a=b','c=d'])
  assert.equal(res.headers['content-range'],'0-1/7')
  assert.equal(res.headers['preference-applied'],'count=exact')
  assert.equal(res.statusCode,206)
  assert.deepEqual(releases.map(x=>x[0]),[206])
})

test('does not follow redirects or retry ambiguous writes',async t=>{
  const {send,calls,releases}=await fixture(t,(req,res)=>{
    if(req.url==='/redirect')return res.writeHead(307,{location:'/other'}).end()
    req.resume()
    req.on('end',()=>req.socket.destroy())
  })
  const [res]=await send({path:'/redirect'})
  assert.equal(res.statusCode,307)
  assert.equal(res.headers.location,'/other')
  assert.equal((await send({},'write'))[0].statusCode,502)
  assert.equal(calls.length,2)
  assert.deepEqual(releases.map(x=>x[0]),[307,0])
})

test('timeout closes upstream and releases only once',async t=>{
  const {send,releases}=await fixture(t,()=>{},{timeoutMs:50})
  assert.equal((await send())[0].statusCode,504)
  assert.deepEqual(releases.map(x=>x[0]),[0])
})

test('rejects queue overflow, absolute destinations and ambiguous auth before forwarding',async t=>{
  const {send,calls}=await fixture(t,()=>{},undefined,async()=>null)
  assert.equal((await send())[0].statusCode,503)
  assert.equal((await send({path:'http://example.org/'}))[0].statusCode,400)
  assert.equal((await send({headers:{connection:'authorization'}}))[0].statusCode,400)
  assert.equal(calls.length,0)
})

test('downstream disconnect cancels queued request', {timeout:2000},async t=>{
  let resolve
  const promise=new Promise(done=>{resolve=done})
  const {open,calls}=await fixture(t,()=>{},undefined,async signal=>{
    resolve(signal)
    await once(signal,'abort')
    return null
  })
  const req=open()
  req.on('error',()=>{})
  req.end()
  const signal=await promise
  req.destroy()
  await once(signal,'abort')
  assert.equal(calls.length,0)
})

test('HEAD metadata and auth failures pass through without leaking cached state', async t=>{
  const {send,releases}=await fixture(t,(req,res)=>{
    if(req.method==='HEAD')return res.writeHead(200,{'content-length':'72','content-range':'0-2/3'}).end()
    res.writeHead(401,{'www-authenticate':'Bearer error="invalid_token"'}).end('{"code":"PGRST301"}')
  })
  const [head,empty]=await send({method:'HEAD'})
  assert.equal(head.headers['content-length'],'72')
  assert.equal(head.headers['content-range'],'0-2/3')
  assert.equal(empty.length,0)
  const [res,body]=await send({method:'GET'})
  assert.equal(res.statusCode,401)
  assert.equal(res.headers['www-authenticate'],'Bearer error="invalid_token"')
  assert.deepEqual(JSON.parse(body),{code:'PGRST301'})
  assert.deepEqual(releases.map(x=>x[0]),[200,401])
})

test('cancels an in-flight query if the caller goes away', {timeout:2000},async t=>{
  let done
  const started=new Promise(resolve=>{done=resolve})
  const {open,releases}=await fixture(t,(req,res)=>{
    req.resume()
    done({closed:once(res,'close')})
  })
  const request=open()
  request.on('error',()=>{})
  request.end('write')
  const {closed}=await started
  request.destroy()
  await closed
  assert.deepEqual(releases.map(x=>x[0]),[499])
})

test('fixed length RPC boundary preserves exact bodies across segments',async t=>{
  const {send,calls,releases}=await fixture(t,async(req,res)=>{
    const chunks=[]
    for await(const part of req) chunks.push(part)
    const body=Buffer.concat(chunks)
    res.writeHead(200,{'content-length':body.length})
    res.write(body.subarray(0,15))
    setImmediate(()=>res.end(body.subarray(15)))
  })
  for(const n of [0,1,42,4096,4097]){
    const body=Buffer.alloc(n,173)
    const [res,received]=await send({headers:{'content-length':n}},body)
    assert.equal(res.statusCode,200)
    assert.deepEqual(received,body)
  }
  assert.equal(calls.length,5)
  assert.equal(releases.length,5)
})

test('late Connection fields strip nominated headers in either order without bleeding into the next request',async t=>{
  const {send,calls}=await fixture(t,(req,res)=>{
    req.resume()
    res.writeHead(200,{'x-drop':'hidden','Connection':'keep-alive, X-Drop',
      'set-cookie':['a=b','c=d','e=f']}).end('ok')
  })
  const [res]=await send({headers:{'x-drop':'hidden',connection:'keep-alive, X-Drop, x-next','x-next':'gone'}})
  assert.equal(calls[0].headers['x-drop'],undefined)
  assert.equal(calls[0].headers['x-next'],undefined)
  assert.equal(res.headers['x-drop'],undefined)
  assert.deepEqual(res.headers['set-cookie'],['a=b','c=d','e=f'])
  assert.equal((await send({headers:{authorization:'Bearer demo',connection:'keep-alive, Authorization'}}))[0].statusCode,400)
  assert.equal((await send({headers:{authorization:['Bearer first','Bearer second']}}))[0].statusCode,400)
  await send({headers:{'x-drop':'visible'}})
  assert.equal(calls.length,2)
  assert.equal(calls[1].headers['x-drop'],'visible')
})

test('flat headers preserve repeated metadata and strip all nominated fields around them',async t=>{
  const {send,calls}=await fixture(t,(req,res)=>{
    req.resume()
    res.writeHead(200,['x-hide','first','set-cookie','a=b','connection','x-hide',
      'x-hide','second','set-cookie','c=d','content-length','2'])
    res.end('ok')
  })
  const [res,body]=await send({headers:{'x-drop':['one','two'],connection:'X-Drop',
    'x-meta':['alpha','beta'],authorization:'Bearer demo'}})
  assert.equal(calls[0].headers['x-drop'],undefined)
  assert.equal(calls[0].headers['x-meta'],'alpha, beta')
  assert.equal(calls[0].headers.authorization,'Bearer demo')
  assert.equal(res.headers['x-hide'],undefined)
  assert.deepEqual(res.headers['set-cookie'],['a=b','c=d'])
  assert.equal(body.toString(),'ok')
})

test('chunked uploads regenerate framing even if nominated by Connection',async t=>{
  const {open,calls}=await fixture(t,async(req,res)=>{
    const chunks=[]
    for await (const chunk of req) chunks.push(chunk)
    res.end(Buffer.concat(chunks))
  })
  const req=open({headers:{connection:'transfer-encoding','transfer-encoding':'chunked'}})
  const waiting=once(req,'response')
  req.write('hello')
  req.end(' world')
  const [res]=await waiting
  const chunks=[]
  for await (const chunk of res) chunks.push(chunk)
  assert.equal(calls[0].headers['transfer-encoding'],'chunked')
  assert.equal(Buffer.concat(chunks).toString(),'hello world')
})
