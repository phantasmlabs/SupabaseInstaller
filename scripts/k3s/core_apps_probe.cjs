const {hosts,session,gateway,tenantChecked} = JSON.parse(require('fs').readFileSync(0,'utf8'))
const {randomBytes,createHash} = require('crypto')
const {S3Client,CreateBucketCommand} = require('@aws-sdk/client-s3')
const env = process.env
const ports = {auth:9999,storage:5000,realtime:4000}
let step = 'init'
async function api(role,path,body,token=env.SERVICE_KEY) {
  step = role+path
  const binary = Buffer.isBuffer(body)
  const res = await fetch('http://'+hosts[role]+':'+ports[role]+path,{
    method:body?'POST':'GET',signal:AbortSignal.timeout(10000),
    headers:{Authorization:'Bearer '+token,'Content-Type':binary?'application/octet-stream':'application/json'},
    body:binary?body:JSON.stringify(body)})
  if(!res.ok) {step+=' '+res.status;throw Error()}
  if(path.startsWith('/object/') && !body) return Buffer.from(await res.arrayBuffer())
  if(body && path==="/admin/custom-providers") return {}
  return res.json()
}
function edge(){return 'http://'+gateway.ip+':8081'}
async function redirect(name,url){
  step=name
  const response=await fetch(url,{redirect:'manual',signal:AbortSignal.timeout(15000)})
  step+=' '+response.status
  if(![302,303,307].includes(response.status)) throw Error()
  return new URL(response.headers.get('location'))
}
async function finish(provider,flow,client){
  if(!flow || client!==flow.client) throw Error()
  const query=new URLSearchParams({state:flow.nonce,[provider==='alipay'?'auth_code':'code']:'fixture'})
  const callback=edge()+'/'+provider+'/'+gateway.project+'/callback?'+query
  const dest=await redirect('gateway callback '+provider,callback)
  if(dest.origin+dest.pathname!=='https://app.example.test/auth/v1/callback' || !dest.searchParams.get('code')) throw Error()
  step='replay '+provider
  if((await fetch(callback,{redirect:'manual',signal:AbortSignal.timeout(5000)})).status!==400) throw Error()
  const result=await redirect('GoTrue callback '+provider,'http://'+hosts.auth+':9999/callback'+dest.search)
  const code=result.searchParams.get('code')
  if(result.origin!=='https://site.example.test' || !code) throw Error()
  const auth=await api('auth','/token?grant_type=pkce',{auth_code:code,code_verifier:flow.verifier},env.ANON_KEY)
  const user=await api('auth','/user',undefined,auth.access_token)
  if(!user.id || auth.user.id!==user.id || !user.identities.some(i=>i.provider==='custom:'+provider)) throw Error()
  return {id:user.id,refresh:auth.refresh_token,client}
}
async function run(){
  let state=session
  const payload = Buffer.from([1,5,0,255,42,67])
  const providers=['wechat','weibo','alipay','taobao','douyin','tiktok']
  if(!session){
    step='create MinIO bucket'
    const client = new S3Client({endpoint:env.GLOBAL_S3_ENDPOINT,region:env.REGION,forcePathStyle:true})
    await client.send(new CreateBucketCommand({Bucket:env.GLOBAL_S3_BUCKET}))
    client.destroy()
    await api('storage','/bucket',{name:'orders',id:'orders'})
    await api('storage','/object/orders/file.bin',payload)
    const login={email:'test@example.com',password:randomBytes(24).toString('hex')}
    const user=await api('auth','/admin/users',{...login,email_confirm:true})
    const auth=await api('auth','/token?grant_type=password',login,env.ANON_KEY)
    state={id:user.id,access:auth.access_token,refresh:auth.refresh_token}
    if(!gateway) for(const provider of providers){
      const base='https://login.example.com/'+provider+'/lab'
      await api('auth','/admin/custom-providers',{name:provider,identifier:'custom:'+provider,provider_type:'oauth2',
        client_id:'test-'+provider,client_secret:randomBytes(32).toString('hex'),enabled:true,email_optional:true,
        authorization_url:base+'/authorize',token_url:base+'/token',userinfo_url:base+'/userinfo'})
    }
  }
  for(const provider of providers){
    const info=await api('auth','/admin/custom-providers/custom:'+provider)
    if(!info.enabled || !info.client_id || (!gateway && info.client_id!=='test-'+provider)) throw Error()
    if(gateway && session){
      const flow=state.flows[provider]
      if(flow.refresh){
        if(info.client_id!==flow.client) throw Error()
        const result=await api('auth','/token?grant_type=refresh_token',{refresh_token:flow.refresh},env.ANON_KEY)
        if(!result.refresh_token || result.user.id!==flow.id || !result.user.identities.some(i=>i.provider==='custom:'+provider)) throw Error()
        flow.refresh=result.refresh_token
      } else {
        state.flows[provider]=await finish(provider,flow,info.client_id)
        continue
      }
    }
    step='authorize '+provider
    const verifier=randomBytes(48).toString('base64url')
    const challenge=createHash('sha256').update(verifier).digest('base64url')
    const query=new URLSearchParams({provider:'custom:'+provider,code_challenge_method:'s256',code_challenge:challenge})
    const response=await fetch('http://'+hosts.auth+':9999/authorize?'+query,
      {redirect:'manual',signal:AbortSignal.timeout(10000)})
    if(![302,303,307].includes(response.status)) throw Error()
    const target=new URL(response.headers.get('location'))
    if(target.origin!=='https://login.example.com' || target.pathname!=='/'+provider+'/'+(gateway?gateway.project:'lab')+'/authorize' ||
       !target.searchParams.get('state') || target.searchParams.get('client_id')!==info.client_id ||
       target.searchParams.get('redirect_uri')!=='https://app.example.test/auth/v1/callback') throw Error()
    if(gateway){
      const platform=await redirect('gateway authorize '+provider,edge()+target.pathname+target.search)
      const nonce=platform.searchParams.get('state')
      const domains={wechat:'open.weixin.qq.com',weibo:'api.weibo.com',alipay:'openauth.alipay.com',taobao:'oauth.taobao.com',douyin:'open.douyin.com',tiktok:'www.tiktok.com'}
      if(platform.hostname!==domains[provider] || !nonce) throw Error()
      state.flows??={}
      const flow={verifier,nonce,client:info.client_id}
      if(session){
        const signed=await finish(provider,flow,info.client_id)
        if(signed.id!==state.flows[provider].id) throw Error()
      } else {
        state.flows[provider]=flow
      }
    }
  }
  if(!state.id || (await api('auth','/user',undefined,state.access)).id!==state.id) throw Error()
  if(session){
    const refreshed=await api('auth','/token?grant_type=refresh_token',{refresh_token:state.refresh},env.ANON_KEY)
    if(refreshed.user.id!==state.id || !refreshed.refresh_token) throw Error()
    state.refresh=refreshed.refresh_token
  }
  if(!(await api('storage','/object/orders/file.bin')).equals(payload)) throw Error()
  if(tenantChecked!==true && !(await api('realtime','/api/tenants/realtime-dev/health',undefined,env.ANON_KEY)).data.healthy) throw Error()
  return state
}
run().then(v=>console.log(JSON.stringify(v))).catch(e=>console.log(JSON.stringify({failed:step+' '+e.name})))
