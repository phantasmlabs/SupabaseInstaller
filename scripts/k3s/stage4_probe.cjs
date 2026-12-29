// Disposable project only. Never send returned credentials to stdout.
const https = require('https')
const fs = require('fs')
const {keys:[anon,service],opaque,session,mode,order,ca} = JSON.parse(fs.readFileSync(0,'utf8'))
const agent = new https.Agent({keepAlive:true,maxSockets:1,ca})
const api = (path,key=anon,token,body,headers={},method=body?'POST':'GET',fresh=false) => new Promise((resolve,reject)=>{
  const req = https.request({hostname:'127.0.0.1',servername:'shop.test',port:8443,agent:fresh?false:agent,ca,path,
    method,timeout:15000,headers:{Host:'shop.test',...(key?{apikey:key}:{}),
      ...(token?{authorization:'Bearer '+token}:{}),...(body?{'content-type':'application/json'}:{}),...headers}},
    res=>{const data=[];res.on('data',chunk=>data.push(chunk));res.on('end',()=>resolve({status:res.statusCode,
        data:Buffer.concat(data),json:()=>JSON.parse(Buffer.concat(data)),headers:res.headers}))})
  req.on('error',reject);req.on('timeout',()=>req.destroy())
  req.end(Buffer.isBuffer(body)?body:body?JSON.stringify(body):undefined)
})
let step='start'
function check(cond){if(!cond)throw Error('unexpected result')}
function ws(){
  return new Promise((resolve,reject)=>{
    const req=https.request({hostname:'127.0.0.1',servername:'shop.test',ca,agent:false,port:8443,
      path:'/realtime/v1/websocket?vsn=1.0.0&apikey='+anon,timeout:4000,
      headers:{Host:'shop.test',Connection:'Upgrade',Upgrade:'websocket','Sec-WebSocket-Version':13,
        'Sec-WebSocket-Key':require('crypto').randomBytes(16).toString('base64')}})
    req.on('upgrade',(res,socket)=>{socket.destroy();resolve(res.statusCode)})
    req.on('response',r=>{r.resume();resolve(r.statusCode)})
    req.on('error',reject);req.on('timeout',()=>req.destroy());req.end()
  })
}
const rest='/rest/v1/edge_orders?select=id&order=id'
async function resumable(){
 const name='resumed-'+order+'.bin',part=6*1024*1024
 const raw=Buffer.concat([Buffer.alloc(part,0x3b),Buffer.from([0xff,0x00,1,2,3])])
 const metadata=Object.entries({bucketName:'orders',objectName:name,contentType:'application/octet-stream'})
   .map(([k,v])=>k+' '+Buffer.from(v).toString('base64')).join(',')
 const headers={'tus-resumable':'1.0.0'}
 step='tus create'
 const start=await api('/storage/v1/upload/resumable',service,service,null,
  {...headers,'upload-length':raw.length,'upload-metadata':metadata,'x-forwarded-prefix':'/invalid'},'POST')
 step+=' '+start.status
 check(start.status===201)
 const location=new URL(start.headers.location)
 step='tus public route'
 check(location.origin==='https://shop.test' && !location.username && !location.password &&
  !location.search && !location.hash && /^\/storage\/v1\/upload\/resumable\/[\w-]+$/.test(location.pathname))
 // Reconnect only to the fixture. Never let a Location header select the destination.
 const path=location.pathname
 const patch=async (offset,chunk)=>{
  const res=await api(path,service,service,chunk,{...headers,'upload-offset':offset,
   'content-type':'application/offset+octet-stream','content-length':chunk.length},'PATCH',true)
  step+=' '+res.status
  check(res.status===204 && Number(res.headers['upload-offset'])===offset+chunk.length)
 }
 step='tus first chunk'
 await patch(0,raw.subarray(0,part))
 step='tus reconnect'
 const head=await api(path,service,service,null,headers,'HEAD',true)
 step+=' '+head.status
 check([200,204].includes(head.status) && Number(head.headers['upload-offset'])===part)
 step='tus final chunk'
 await patch(part,raw.subarray(part))
 step='tus bytes'
 const file=await api('/storage/v1/object/orders/'+name,service,service)
 check(file.status===200 && file.data.equals(raw))
}
async function heartbeat(){
 const WebSocket=require('ws')
 step='WebSocket keepalive'
 const client=new WebSocket('wss://127.0.0.1:8443/realtime/v1/websocket?vsn=1.0.0&apikey='+anon,
   {headers:{Host:'shop.test'},servername:'shop.test',ca,handshakeTimeout:5000})
 try{
  await new Promise((yes,no)=>{client.once('open',yes);client.on('error',no)})
  for(const ref of ['1','2','3']){
   if(ref!=='1')await new Promise(done=>setTimeout(done,12000))
   await new Promise((resolve,reject)=>{
    const timeout=setTimeout(reject,4000)
    function receive(b){
     const msg=JSON.parse(b.toString())
     if(msg.event==='phx_reply' && msg.ref===ref && msg.payload.status==='ok'){
      clearTimeout(timeout);client.off('message',receive);resolve()
     }
    }
    client.on('message',receive)
    client.send(JSON.stringify({topic:'phoenix',event:'heartbeat',payload:{},ref}))
   })
  }
 }finally{client.terminate()}
}
async function main(){
 if(['cache','invalidate','fallback'].includes(mode)){
   const path='/rest/v1/stage4_catalog'
   step=mode
   async function read(url=path,key=anon,token,headers){
     const r=await api(url,key,token,null,headers)
     check(r.status===200 && JSON.stringify(r.json())===JSON.stringify([{id:order}]))
     return r.headers['x-sbi-cache']||'DIRECT'
   }
   const first=await read()
   step+=' '+first
   if(mode==='fallback'){
     check(first==='DIRECT')
     console.log(JSON.stringify({origin:true}));return
   }
   if(mode==='invalidate')check(first==='MISS')
   const second=await read()
   step+=' '+second
   check(second==='HIT')
   step='cross-tenant bypass'
   check(await read(path,anon,session.access)==='DIRECT' && await read(path,service,service)==='DIRECT')
   check(await read(path+'?select=id')==='DIRECT')
   check(['BYPASS','DIRECT'].includes(await read(path,anon,null,{cookie:'test=yes'})))
   check((await api(path,'retired')).status===401)
   console.log(JSON.stringify({first,second,privateBypass:true}));return
 }
 if(mode==='keepalive'){
   await heartbeat()
   console.log(JSON.stringify({heartbeats:3}));return
 }
 if(mode==='extra'){
   step='chunked upload'
   const url='/storage/v1/object/orders/part-'+order
   const status=await new Promise((resolve,reject)=>{
     const req=https.request({hostname:'127.0.0.1',servername:'shop.test',agent,port:8443,path:url,
       method:'POST',timeout:5000,headers:{Host:'shop.test',apikey:service,authorization:'Bearer '+service,
       'content-type':'application/octet-stream','transfer-encoding':'chunked'}},
       res=>{res.resume();resolve(res.statusCode)})
     req.on('error',reject);req.on('timeout',()=>req.destroy())
     req.write(Buffer.from('first-'));req.end(Buffer.from('second'))
   })
   step+=' '+status
   check(status===200 && (await api(url,service,service)).data.toString()==='first-second')
   await resumable()
   console.log(JSON.stringify({chunked:true,resumedBytes:6*1024*1024+5}));return
 }
 if(mode==='reconnect'){
   step='after restart'
   check(await ws()===101 && (await api(rest)).status===200)
   console.log(JSON.stringify({reconnected:true}));return
 }
 if(mode==='bench'){
   for(let i=0;i<5;i++)check((await api(rest)).status===200)
   const lat=[],start=performance.now()
   for(let i=0;i<60;i++){
     const t=performance.now(),r=await api(rest)
     check(r.status===200 && r.json().length===0)
     lat.push(performance.now()-t)
   }
   lat.sort((a,b)=>a-b)
   console.log(JSON.stringify({rps:60000/(performance.now()-start),p95:lat[56],p99:lat[59],errors:0}))
   return
 }
 for(const [path,key,expected] of [
  [rest,null,401],[rest,'retired',401],['/api/projects',service,404],['/realtime/v1/api/tenants',service,403],
  ['/functions/v1/bgsgs/v1/internal/poll',service,404],['/functions/v1/customer',anon,200],
  ['/functions/v1/customer',opaque.supabasePublishableKey,200],['/functions/v1/customer',opaque.supabaseSecretKey,200],
  ['/functions/v1/customer',opaque.supabasePublishableKey+'x',401],['/auth/v1/.well-known/jwks.json',anon,200]]){
   step=path.split('?')[0]+' '+expected
   const r=await api(path,key)
   step+=' got '+r.status
   check(r.status===expected)
   if(path.includes('customer') && expected===200) check(r.data.toString()==='customer-ok')
   if(path.includes('jwks'))check(r.json().keys.every(k=>!k.d&&!k.k))
 }
 step='bad signature'
 check((await api('/functions/v1/customer',anon,opaque.anonKeyAsymmetric+'A')).status===401)
 step='host'
 check((await api(rest,anon,null,null,{Host:'foreign.test'})).status===421)
 step='system gateway'
 const system='/functions/v1/bgsgs/v1/order'
 const options=await api(system,null,null,null,{},'OPTIONS')
 check(options.status===204 && options.headers['access-control-allow-origin']==='*')
 check((await api(system,anon)).status===405)
 check((await api(system,'retired',null,{id:order})).status===401)
 for(const route of ['poll','reset','match'])
  check((await api('/functions/v1/bgsgs/v1/internal/'+route,service,service,{id:order})).status===404)
 const bg=await api(system,anon,anon,{id:order},{'x-bgsgs-agent':'lab','x-bgsgs-token':'fixture','x-bgsgs-clock':'forged'})
 check(bg.status===200 && bg.json().id===order && bg.json().calls===1)
 step='OAuth redirect'
 check([302,303,307].includes((await api('/auth/v1/authorize?provider=custom:wechat',null)).status))
 step='RLS'
 check((await api(rest)).json().length===0)
 check((await api(rest,anon,session.access)).json().length===1)
 check((await api(rest,service)).json().length>=2)
 check((await api(rest,opaque.supabaseSecretKey,session.access)).json().length===1)
 check((await api(rest)).json().length===0)
 step='signed object'
 const sign=await api('/storage/v1/object/sign/orders/file.bin',service,service,{expiresIn:60})
 check(sign.status===200)
 const object=await api('/storage/v1'+sign.json().signedURL,anon)
 check(object.status===200 && object.data.equals(Buffer.from([1,5,0,255,42,67])))
 step='websocket'
 const status=await ws();step+=' '+status;check(status===101 && await ws()===101)
 step='single write'
 const inserted=await api('/rest/v1/edge_orders',service,service,{id:order},{'x-envoy-retry-on':'5xx'})
 check(inserted.status===201)
 check((await api('/rest/v1/edge_orders?id=eq.'+order,service)).json().length===1)
 console.log(JSON.stringify({verified:true}))
}
main().catch(e=>{console.log(JSON.stringify({failed:step,code:e.code}));process.exitCode=1}).finally(()=>agent.destroy())
