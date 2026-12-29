// v1 Phoenix protocol. Never print JWTs, channel data or raw socket errors.
const WS = require('ws')
const {ips,token,mode,id,rest} = JSON.parse(require('fs').readFileSync(0,'utf8'))
const sockets=[]
let step='connect'
const sleep=ms=>new Promise(resolve=>setTimeout(resolve,ms))
async function connect(ip) {
  const ws=new WS('ws://'+ip+':4000/socket/websocket?vsn=1.0.0&apikey='+process.env.ANON_KEY,
    {headers:{Host:'realtime-dev.supabase-realtime:4000'},handshakeTimeout:5000})
  sockets.push(ws)
  const inbox=[]
  ws.on('message',b=>inbox.push(JSON.parse(b)))
  await new Promise((ok,fail)=>{ws.on('open',ok);ws.on('error',fail)})
  async function wait(filter) {
    for(let i=0;i<200;i++){
      const n=inbox.findIndex(filter)
      if(n>=0)return inbox.splice(n,1)[0]
      await sleep(100)
    }
    step+=' '+ws.readyState+' '+inbox.map(m=>m.event).slice(0,8).join(',')
    throw Error()
  }
  let seq=0
  const joins={}
  async function send(topic,event,payload,expect='ok'){
    const ref=String(++seq)
    if(event==='phx_join')joins[topic]=ref
    ws.send(JSON.stringify({topic,event,payload,ref,join_ref:joins[topic]}))
    if(!expect)return
    const reply=await wait(m=>m.ref===ref&&m.event==='phx_reply')
    if(reply.payload.status!==expect || (expect==='error'&&!/permissions|unauthorized/i.test(JSON.stringify(reply.payload.response)))) {
      step+=' '+reply.payload.status
      throw Error()
    }
  }
  return {send,wait,inbox}
}
async function run(){
  const a=await connect(ips[0]),b=await connect(ips[1])
  for(const [n,c] of [a,b].entries()){
    step='heartbeat '+n
    await c.send('phoenix','heartbeat',{})
    if(mode==='gap')continue
    step='private '+n
    await c.send('realtime:members','phx_join',{access_token:token,config:{private:true,broadcast:{ack:true},presence:{enabled:true,key:'p'+n},postgres_changes:[]}},mode==='revoked'?'error':'ok')
  }
  if(mode==='gap'){
    step='partition broadcast'
    const config={broadcast:{ack:true},presence:{key:''},postgres_changes:[]}
    for(const c of [a,b])await c.send('realtime:gap','phx_join',{access_token:token,config})
    await a.send('realtime:gap','broadcast',{type:'broadcast',event:'order',payload:{id}})
    await sleep(2300)
    return {received:b.inbox.filter(m=>m.event==='broadcast'&&m.payload.payload.id===id).length}
  }
  if(mode==='revoked')return {denied:true}
  step='presence'
  await b.send('realtime:members','presence',{type:'presence',event:'track',payload:{player:'b'}})
  await a.send('realtime:members','presence',{type:'presence',event:'track',payload:{player:'a'}})
  await sleep(1600)

  step='broadcast'
  await a.send('realtime:members','broadcast',{type:'broadcast',event:'order',payload:{id}})
  const broadcast=await b.wait(m=>m.event==='broadcast'&&m.payload.payload.id===id).then(()=>true,()=>false)
  step='subscribe broadcast='+broadcast
  for(const c of [a,b]){
    await c.send('realtime:orders','phx_join',{access_token:token,config:{broadcast:{ack:true},presence:{key:''},
      postgres_changes:[{event:'INSERT',schema:'public',table:'stage5_events'}]}})
    step+=' joined'
    await c.wait(m=>m.event==='system'&&m.payload.extension==='postgres_changes'&&m.payload.status==='ok')
  }
  step='commit'
  const url='http://'+rest+':3000/stage5_events'
  const headers={Authorization:'Bearer '+token,'Content-Type':'application/json'}
  if(mode==='recover'){
    const missed=await fetch(url+'?id=eq.503',{headers,signal:AbortSignal.timeout(5000)})
    if(!missed.ok||(await missed.json()).length!==1)throw Error()
  }
  const r=await fetch(url,{method:'POST',headers,body:JSON.stringify({id}),signal:AbortSignal.timeout(5000)})
  if(r.status!==201){step+=' '+r.status;throw Error()}
  step='changes'
  const same=m=>m.event==='postgres_changes'&&m.payload.data.record.id===id
  for(const c of [a,b])await c.wait(same)
  await sleep(300)
  const duplicates=[a,b].map(c=>c.inbox.filter(same).length)
  const read=await fetch(url+'?id=eq.'+id,{headers,signal:AbortSignal.timeout(5000)})
  if((await read.json()).length!==1)throw Error()
  const presence=b.inbox.some(m=>m.event.startsWith('presence_')&&JSON.stringify(m.payload).includes('"player":"a"'))
  return {presence,broadcast,changes:2,duplicates,events:b.inbox.map(m=>m.event).slice(0,10)}
}
run().then(v=>console.log(JSON.stringify(v))).catch(()=>console.log(JSON.stringify({failed:step}))).finally(()=>sockets.forEach(s=>s.terminate()))
