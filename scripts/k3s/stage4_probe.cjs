// Disposable project only. Never send returned credentials to stdout.
const https = require('https')
const fs = require('fs')
const {keys:[anon,service],opaque,session,mode,order,ca} = JSON.parse(fs.readFileSync(0,'utf8'))
const agent = new https.Agent({keepAlive:true,maxSockets:1,ca})
const api = (path,key=anon,token,body,headers={}) => new Promise((resolve,reject)=>{
  const req = https.request({hostname:'127.0.0.1',servername:'shop.test',port:8443,agent,path,
    method:body?'POST':'GET',timeout:5000,headers:{Host:'shop.test',...(key?{apikey:key}:{}),
      ...(token?{authorization:'Bearer '+token}:{}),...(body?{'content-type':'application/json'}:{}),...headers}},
    res=>{const data=[];res.on('data',chunk=>data.push(chunk));res.on('end',()=>resolve({status:res.statusCode,
        data:Buffer.concat(data),json:()=>JSON.parse(Buffer.concat(data)),headers:res.headers}))})
  req.on('error',reject);req.on('timeout',()=>req.destroy());req.end(body?JSON.stringify(body):undefined)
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
async function main(){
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
   console.log(JSON.stringify({chunked:true}));return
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
