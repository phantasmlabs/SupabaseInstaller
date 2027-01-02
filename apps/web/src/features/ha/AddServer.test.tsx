import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { CapacityProject } from './HAClustersPage'

const project = 'ha.k3s-shop'
const control = {protocol:1,release:'a'.repeat(64),features:['lifecycle','releases','realtime','envoy']}
const fingerprint = 'SHA256:' + 'a'.repeat(43)
const approval = 'f'.repeat(64)
const ssh = { host:'10.0.0.12', user:'root', port:22, fingerprint }
const aliyun = { region:'cn-hangzhou', zone:'cn-hangzhou-h', instanceType:'ecs.demo', diskGiB:100, hourlyCents:57 }
const user = userEvent.setup()
const click = async (name: string) => user.click(await screen.findByRole('button', { name }))
const menu = async (name:string) => {
  await click('Actions')
  await user.click(await screen.findByRole('menuitem',{name}))
}
const upload = () => user.upload(screen.getByLabelText(/SSH private key/),new File(['key'],'test.pem'))

function mount(enabled = true, cloud = false, starter?:object, mixed = false, health?:object, idleCDC = false, denied?:string, witnessPhase?:string) {
  const client = new QueryClient()
  client.setQueryData(['session'],{ aliyun:cloud, projectServers:enabled, haPreflight:true, k3sSocial:{id:project, name:'shop', namespace:'prod'} })
  const commands: object[] = []
  const policy = {enabled:false,minReplicas:1,maxReplicas:3,cpuPercent:70,maxWorkers:0,budgetCents:0}
  let preview = {...policy, approval, expires:Math.floor(Date.now()/1000)+120}
  const base = { phase:witnessPhase, control, runtimeState:'running', starter, health, busy:false, cluster:'east', nodes:[{name:'a',ip:'10.0.0.11',ready:true},...(mixed?[{name:'b',role:'mixed',ip:'10.0.0.13',ready:true}]:[]),...(witnessPhase?[{name:"vote",role:"witness",ready:true}]:[])], ssh:true, aliyun:true }
  vi.stubGlobal('fetch', vi.fn(async (url:string, init:RequestInit) => {
    if (cloud && url === '/api/host/aliyun') return Response.json({
      connected:true,region:'cn-hangzhou',inventory:['primary','spare','paused'].map((name,i)=>({
        id:'i-test-'+i, name, ip:'10.0.0.'+(11+i), status:i===2?'Stopped':'Running', zone:'cn-hangzhou-h'
      })),
    })
    if (url === '/api/projects/'+project+'/services') return Response.json({services:{auth:true}})
    expect(url).toBe('/api/projects/'+project+'/servers')
    if (init.method !== 'POST') return Response.json(base)
    const req = JSON.parse(String(init.body))
    commands.push(req)
    if (req.operation==='realtimeRepair' && req.action===denied)
      return Response.json({error:{code:'IDLE_CDC_BLOCKED',message:'Idle CDC paused. CPU usage must be at or below 75% on both Realtime hosts.'}},{status:409})
    if (/^(realtime|envoy)/.test(req.operation)) {
      const review = req.operation.startsWith('realtime')
        ? {phase:'paired',members:['a','b'],registered:true,idleCDC:req.action==='lifecyclePlan' && req.operation==='realtimeRepair' && idleCDC}
        : {phase:'nginx',active:'nginx',totalSeconds:req.envoyTotal ?? 410,idleSeconds:req.envoyIdle ?? 160}
      return Response.json({lifecycle:{operation:req.operation,review,count:req.operation.endsWith('Inspect') ? 0 : 1,
        approval:req.action==='lifecyclePlan' ? approval : undefined}})
    }
    if (req.action === 'lifecyclePlan' || req.action === 'lifecycleApply')
      return Response.json({lifecycle:{operation:req.operation, count:5, approval:req.action === 'lifecyclePlan' ? approval : undefined}})
    if (req.action === 'scalingStatus') return Response.json({policy})
    if (req.action === 'scalingPlan') {
      preview = {...preview,...req}
      return Response.json({policy,preview})
    }
    if (req.action === 'scalingApply') return Response.json({policy:preview})
    if (req.action === 'drainFingerprint') return Response.json({fingerprint})
    if (req.action === 'drain') return Response.json({...base,busy:true,phase:'draining',progress:'Moving workloads'})
    if (req.action === 'drainFinish') return Response.json({...base,nodes:[{uid:req.uid,name:req.node,ip:req.host,ready:false,removable:true}],phase:'draining',busy:true,progress:'Final checks'})
    if (req.action === 'fingerprint') return Response.json({fingerprint:req.host==='10.0.0.14'?'SHA256:'+'b'.repeat(43):fingerprint})
    if (req.action === 'haPlan') return Response.json({...base,haPlan:{
      approval,expires:Math.floor(Date.now()/1000)+120,
      targets:req.targets.map(({privateKey:_,...rest}: Record<string,string>)=>rest),
    }})
    if (req.action === 'haApply') return Response.json({...base,phase:'joining',busy:true,haStage:req.targets[0].role,progress:'Installing voters'})
    if (req.action === 'plan') return Response.json({...base,phase:'planned',plan:{
      ...(req.provider === 'ssh' ? ssh : aliyun), provider:req.provider, role:req.role, approval, expires:Math.floor(Date.now()/1000)+120,
    }})
    return Response.json({...base,phase:'joining',busy:true})
  }))
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/'+project+'/overview']}>
    <Routes><Route path="/projects/:projectId/overview" element={<CapacityProject />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  return {commands,client}
}

it('keeps join controls off unconfigured projects', async () => {
  mount(false)
  await screen.findByText('shop')
  expect(screen.queryByText('Add Server')).toBeNull()
})
it('shows newly joined workers on overview and only offers SSH', async () => {
  const { client, commands } = mount()
  await screen.findByText(/10.0.0.11/)
  const key = ['project-servers',project]
  client.setQueryData(key, { cluster:'east', ssh:true, phase:'joined', nodes:[{name:'worker-b',ip:'10.0.0.12',ready:true}] })
  expect(await screen.findByText('worker-b')).toBeVisible()
  expect(screen.queryByText(/10.0.0.11/)).toBeNull()
  await menu('Add Server')
  expect(screen.queryByText('Alibaba Cloud')).toBeNull()
  expect(screen.getByLabelText('Server IPv4')).toBeVisible()
  expect(commands).toEqual([])
})
it('binds SSH verification to a host and never caches private key material', async () => {
  const { commands,client } = mount()
  await menu('Add Server')
  const host = await screen.findByLabelText('Server IPv4')
  fireEvent.change(host,{target:{value:'10.0.0.15'}})
  await click('Check fingerprint')
  await screen.findByText(fingerprint)
  fireEvent.change(host,{target:{value:ssh.host}})
  expect(screen.queryByText(fingerprint)).toBeNull()
  await click('Check fingerprint')
  await user.click(await screen.findByLabelText(/verified this Ed25519/))
  await upload()
  await click('Preview plan')
  await user.click(await screen.findByLabelText(/Install K3s/))
  await upload()
  await click('Join cluster')
  await waitFor(() => expect(commands.slice(2)).toEqual([
    {action:'plan',provider:'ssh',...ssh,privateKey:'key'}, {action:'apply',approval,privateKey:'key'},
  ]))
  expect(JSON.stringify(client.getQueryData(['project-servers',project]))).not.toContain('privateKey')
})
it('requires a new matching preview after edits and only redeploys on existing workers', async () => {
  const { commands } = mount()
  await menu('Autoscaling')
  await user.click(await screen.findByLabelText('Enable autoscaling'))
  await click('Preview changes')
  await screen.findByText('Save and redeploy')
  fireEvent.change(screen.getByLabelText('Maximum replicas'), {target:{value:'5'}})
  expect(screen.queryByText('Save and redeploy')).toBeNull()
  await click('Preview changes')
  await click('Save and redeploy')
  await screen.findByText('Autoscaling policy deployed.')
  const policy = {action:'scalingPlan',enabled:true,minReplicas:1,maxReplicas:3,cpuPercent:70,maxWorkers:0,budgetCents:0}
  expect(commands).toEqual([{action:'scalingStatus'},policy,{...policy,maxReplicas:5},{action:'scalingApply',approval}])
})

it('confirms only released workers and pins the original identity',async()=>{
  const {client,commands}=mount()
  await screen.findByText(/10.0.0.11/)
  client.setQueryData(['project-servers',project],{cluster:'east',nodes:[
    {name:'anchor',uid:'control',ip:'10.0.0.11',ready:false,control:true,removable:true},
    {name:'gone',uid:'original',ip:'10.0.0.12',ready:false,removable:true},
  ]})
  await click('Remove node')
  await click('Cancel')
  expect(commands).toEqual([])
  await click('Remove node')
  await click('Confirm removal')
  await waitFor(()=>expect(commands).toEqual([{action:'forgetReleased',node:'gone',uid:'original',host:'10.0.0.12'}]))
  await waitFor(()=>expect(screen.queryByText('Remove node')).toBeNull())
})

it('pins and confirms an online worker, showing progress without retaining SSH credentials', async()=>{
  const {client,commands}=mount()
  await screen.findByText(/10.0.0.11/)
  const key=['project-servers',project]
  const worker={name:'worker',uid:'uid',ip:ssh.host,ready:true,drainable:true}
  client.setQueryData(key,{cluster:'east',ssh:true,nodes:[worker,{...worker,name:'anchor',control:true,uid:'anchor'}]})
  await click('Drain & remove')
  expect(commands).toEqual([])
  await click('Check fingerprint')
  await screen.findByText(fingerprint)
  await user.click(screen.getByLabelText(/verified the host fingerprint/))
  await upload()
  await click('Confirm drain')
  await screen.findByText('Moving workloads')
  const pin={node:'worker',uid:'uid',host:ssh.host,port:22}
  expect(commands).toEqual([{action:'drainFingerprint',...pin},{action:'drain',...pin,user:'root',fingerprint,privateKey:'key'}])
  expect(JSON.stringify(client.getQueryData(key))).not.toContain('privateKey')
  client.setQueryData(key,{cluster:'east',phase:'failed',resumeUID:'uid',nodes:[{...worker,ready:false,removable:true}]})
  await click('Retry removal')
  expect(screen.queryByText('Remove node')).toBeNull()
  await click('Confirm removal')
  await screen.findByText('Final checks')
  expect(screen.queryByText('Remove node')).toBeNull()
  client.setQueryData(key,{cluster:'east',phase:'drained',nodes:[]})
  await screen.findByText(/Worker removed/)
  expect(commands.at(-1)).toEqual({action:'drainFinish',node:'worker',uid:'uid',host:ssh.host})
})

it('selects an existing server without contacting it and invalidates stale targets',async () => {
  const {client,commands}=mount(true,true)
  await menu('Add Server')
  expect(await screen.findByRole('button',{name:/primary.*Already joined/})).toBeDisabled()
  expect(screen.getByRole('button',{name:/paused.*Not running/})).toBeDisabled()
  await user.type(screen.getByLabelText('Search servers'),'i-test-1')
  expect(screen.queryByText('paused')).toBeNull()
  await user.click(screen.getByRole('button',{name:/spare/}))
  expect(screen.getByLabelText('Server IPv4')).toHaveValue(ssh.host)
  expect(screen.getByLabelText('Server IPv4')).toHaveAttribute('readonly')
  expect(commands).toEqual([])
  await click('Check fingerprint')
  expect(commands).toEqual([{action:'fingerprint',host:ssh.host,port:22}])
  await screen.findByText(fingerprint)
  client.setQueryData(['host-aliyun'],{connected:true,inventory:[]})
  await screen.findByText(/no longer available/)
  expect(screen.queryByText(fingerprint)).toBeNull()
  await click('Back to servers')
  await click('Manual SSH')
  expect(screen.getByLabelText('Server IPv4')).toHaveValue('')
})

it('keeps invalid public keys out of the SSH request and explains why the selection cleared', async () => {
  const { commands } = mount()
  await menu('Add Server')
  fireEvent.change(await screen.findByLabelText('Server IPv4'), {target:{value:ssh.host}})
  await click('Check fingerprint')
  await user.click(await screen.findByLabelText(/verified this Ed25519/))
  const input = screen.getByLabelText(/SSH private key/)
  await user.upload(input, new File(['ssh-ed25519 public'], 'key.pub'))
  await click('Preview plan')
  expect(await screen.findByRole('alert')).toHaveTextContent('matching unencrypted private key')
  expect(screen.getByText(/cleared after each request/)).toBeVisible()
  expect(input).toHaveValue('')
  expect(commands).toHaveLength(1)
})

it('keeps SSH workers available without an active starter controller', async () => {
  mount(true,false,{available:false,phase:'unavailable'})
  await menu('Add Server')
  expect(await screen.findByRole('radio',{name:'App worker'})).toBeChecked()
  expect(screen.getByRole('radio',{name:'Witness'})).toBeDisabled()
  expect(screen.getByText(/failover controller is unavailable/)).toBeVisible()
})
it.each([
  ['witness', {phase:'single',witnessFirst:true}, /Both votes are required/],
  ['standby', {phase:'awaiting-standby',witness:'vote-a'}, /all three servers/],
  ['mixed', {phase:'awaiting-standby',witness:'vote-a'}, /all three servers/],
  ['standby', {phase:'single'}, /Both servers must stay online/],
  ['mixed', {phase:'single'}, /Both servers must stay online/],
  ['witness', {phase:'awaiting-witness',standby:'data-b',synchronous:true}, /quorum and replication checks/],
] as const)('binds the %s role to its SSH plan in %o', async (role,starter,notice) => {
  const { commands } = mount(true,false,{available:true,...starter})
  await menu('Add Server')
  const witness = await screen.findByRole('radio',{name:'Witness'})
  const standby = screen.getByRole('radio',{name:'DB standby'})
  expect(witness).toHaveProperty('disabled', role !== 'witness')
  expect(standby).toHaveProperty('disabled', starter.phase === 'awaiting-witness')
  await user.click(role === 'witness' ? witness : role === 'mixed' ? screen.getByRole('radio',{name:'Mixed node'}) : standby)
  fireEvent.change(screen.getByLabelText('Server IPv4'),{target:{value:ssh.host}})
  await click('Check fingerprint')
  await user.click(await screen.findByLabelText(/verified this Ed25519/))
  await upload()
  await click('Preview plan')
  expect(await screen.findByLabelText(role === 'witness' ? /Install K3s/ : /replicate the project database/)).toBeVisible()
  expect(screen.getByText(notice)).toBeVisible()
  expect(commands.at(-1)).toEqual({role,action:'plan',provider:'ssh',...ssh,privateKey:'key'})
})
it('shows verified replication and keeps protected members out of worker drain', async () => {
  const { client } = mount()
  await screen.findByText(/10.0.0.11/)
  const now=Math.floor(Date.now()/1000)
  client.setQueryData(['project-servers',project], {cluster:'east',ssh:true,
    health:{at:now,quorum:'ready',voters:3,controller:'recorded',holder:'a',term:1,heartbeat:now,writer:'a',sync:1,expected:1},starter:{
    phase:'protected',primary:'a',standby:'b',witness:'w',synchronous:true,automatic:true,available:true,
  },nodes:[
    {name:'a',role:'primary',ip:'10.0.0.11',ready:true},
    {name:'b',role:'mixed',ip:'10.0.0.12',ready:true,drainable:true,uid:'b-uid'},
    {name:'w',role:'witness',ip:'10.0.0.13',ready:true},
  ]})
  expect(await screen.findByText('Synchronous replication')).toBeVisible()
  expect(screen.getByText('Automatic failover enabled')).toBeVisible()
  expect(screen.getByRole('img',{name:'a replicates to b'})).toBeVisible()
  expect(screen.queryByText('Drain & remove')).toBeNull()
})

it('keeps the witness locked without confirmed synchronization', async () => {
  mount(true,false,{phase:'awaiting-witness',available:true,standby:'b',synchronous:false,automatic:true})
  await menu('Add Server')
  expect(await screen.findByRole('radio',{name:'Witness'})).toBeDisabled()
  expect(screen.getByRole('radio',{name:'DB standby'})).toBeDisabled()
  expect(screen.getByRole('radio',{name:'Mixed node'})).toBeDisabled()
  expect(screen.queryByText('Automatic failover enabled')).toBeNull()
})


it.each([true,false])('previews and confirms one HA rollout with existing standby = %s', async existing => {
  const privateKey = '-----BEGIN OPENSSH PRIVATE KEY-----\ntest-secret\n-----END OPENSSH PRIVATE KEY-----'
  const {commands,client} = mount(true,true,existing ?
    {phase:'awaiting-witness',available:true,synchronous:true,standby:'b'} : {phase:'single',available:true},existing)
  await click('Set up Elastic HA')
  const inputs = screen.getAllByLabelText('Server IPv4')
  expect(inputs).toHaveLength(existing?1:2)
  await screen.findAllByRole('option',{name:/spare/})
  await user.selectOptions(screen.getAllByRole('combobox')[0], 'i-test-1/10.0.0.12')
  if (!existing) {
    await user.type(inputs[1],'10.0.0.12')
    await click('Check fingerprints')
    expect(await screen.findByText(/Use a different server/)).toBeVisible()
    await user.clear(inputs[1])
    await user.type(inputs[1],'10.0.0.14')
  }
  await click('Check fingerprints')
  for (const input of await screen.findAllByLabelText(/SSH private key/))
    await user.upload(input,new File([privateKey],'test.pem'))
  await user.click(screen.getByLabelText(/I verified the fingerprint/))
  await click('Preview plan')
  const deploy = await screen.findByRole('button',{name:'Deploy Elastic HA'})
  expect(commands).not.toContainEqual(expect.objectContaining({action:'haApply'}))
  await user.click(deploy)
  await screen.findByText(/Installing voters/)
  const targets = existing ? [{...ssh,privateKey,role:'witness'}] :
    [{...ssh,privateKey,role:'mixed'},{...ssh,host:'10.0.0.14',fingerprint:'SHA256:'+'b'.repeat(43),privateKey,role:'witness'}]
  expect(commands.slice(-2)).toEqual([{action:'haPlan',targets},{action:'haApply',approval,targets}])
  expect(JSON.stringify(client.getQueryData(['project-servers',project]))).not.toContain('test-secret')
})

it('keeps manual joins available when HA entry prerequisites are missing', async () => {
  mount(true,false,{phase:'single',available:true,entry:{phase:'blocked',message:'Configure HTTPS first.'}})
  expect(await screen.findByText('Configure HTTPS first.')).toBeVisible()
  expect(screen.getByRole('button',{name:'Set up Elastic HA'})).toBeDisabled()
  await click('Actions')
  expect(await screen.findByRole('menuitem',{name:'Add Server'})).toBeEnabled()
})

it('blocks lifecycle and managed actions on legacy or incomplete control services',async()=>{
  const {client,commands} = mount(true,false,undefined,true)
  await screen.findByText(/10.0.0.11/)
  const live = client.getQueryData<object>(['project-servers',project])
  for (const unverified of [undefined,{...control,features:['lifecycle']}]) {
    client.setQueryData(['project-servers',project],{...live,control:unverified})
    await click('Actions')
    expect(await screen.findByText(/node guard not verified/)).toBeVisible()
    for (const name of ['Update Supabase runtime','Realtime cluster','Restart Project','Delete Project']) {
      expect(screen.getByRole('menuitem',{name})).toHaveAttribute('aria-disabled','true')
    }
    await user.keyboard('{Escape}')
  }
  expect(commands).toEqual([])
})

it('groups bound cluster actions and requires a preview and exact name before soft deletion',async()=>{
  const {commands} = mount()
  await screen.findByText(/10.0.0.11/)
  await click('Actions')
  expect((await screen.findAllByRole('menuitem')).map(item=>item.textContent?.trim())).toEqual([
    'Refresh','Autoscaling','Add Server','Stop Project','Restart Project','Update Supabase runtime',
    'Clean project workspace','Delete Project',
  ])
  await user.click(screen.getByRole('menuitem',{name:'Delete Project'}))
  expect(commands).toEqual([])
  await click('Preview changes')
  const input = await screen.findByLabelText('Type shop to confirm')
  await user.type(input,'other')
  expect(screen.getByRole('button',{name:'Delete Project'})).toBeDisabled()
  await user.clear(input)
  await user.type(input,'shop')
  await user.type(screen.getByLabelText('Administrator password'),'mock-pass')
  await click('Delete Project')
  expect(commands).toEqual([{action:'lifecyclePlan',operation:'delete'},
    {action:'lifecycleApply',operation:'delete',confirmation:'shop',adminPassword:'mock-pass',approval}])
})

it.each([['stopped','Start Project','start'],['deleted','Restore Project','restore']])(
  'offers recovery for a %s cluster without changing membership',async(runtimeState,label,operation)=>{
    const {client,commands} = mount()
    await screen.findByText(/10.0.0.11/)
    client.setQueryData(['project-servers',project],{control,runtimeState,cluster:'east',nodes:[],busy:false})
    await screen.findByText(runtimeState === 'stopped' ? 'Stopped' : 'Soft-deleted')
    await menu(label)
    await click('Preview changes')
    await click(label)
    expect(commands).toEqual([{action:'lifecyclePlan',operation},{action:'lifecycleApply',operation,approval}])
  })

it('keeps failover prerequisites online on a witnessed cluster',async()=>{
  mount(true,false,{phase:'protected',witness:'vote-a',automatic:true})
  await screen.findByText(/10.0.0.11/)
  await click('Actions')
  for (const name of ['Stop Project','Delete Project']) {
    expect(await screen.findByRole('menuitem',{name})).toHaveAttribute('aria-disabled','true')
  }
})

it('keeps Realtime membership read-only until a distinct repair is reviewed',async()=>{
  const {commands}=mount(true,false,{phase:'awaiting-witness',primary:'a',standby:'b'},true)
  await screen.findByText(/10.0.0.11/)
  await menu('Realtime cluster')
  await click('Preview changes')
  expect(await screen.findByText('Hosts · a, b')).toBeVisible()
  expect(screen.queryByLabelText('Administrator password')).toBeNull()
  expect(screen.getByRole('button',{name:'Inspect Realtime'})).toBeDisabled()
  await user.selectOptions(screen.getByRole('combobox',{name:'Realtime action'}),'realtimeRepair')
  await click('Preview changes')
  expect(await screen.findByRole('button',{name:'Repair Realtime'})).toBeDisabled()
  expect(screen.getByText(/Both members will restart/)).toBeVisible()
  await user.type(screen.getByLabelText('Administrator password'),'mock-pass')
  await click('Repair Realtime')
  expect(commands).toEqual([{action:'lifecyclePlan',operation:'realtimeInspect'},
    {action:'lifecyclePlan',operation:'realtimeRepair'},
    {action:'lifecycleApply',operation:'realtimeRepair',approval,adminPassword:'mock-pass'}])
})

it.each([true,false])('accepts only a verified idle repair on a witnessed cluster (idle %s)',async idle=>{
  const now=Math.floor(Date.now()/1000)
  const {commands}=mount(true,false,{phase:'protected',witness:'vote',primary:'a',standby:'b',automatic:true,
    synchronous:true},true,{at:now,heartbeat:now,writer:'a',controller:'recorded',
    term:1,holder:'a',quorum:'ready',sync:1,expected:1,voters:3},idle)
  await screen.findByText(/10.0.0.11/)
  await menu('Resume idle CDC')
  expect(screen.queryByLabelText('Realtime action')).toBeNull()
  await click('Preview changes')
  if (!idle) {
    expect(await screen.findByText(/Idle CDC recovery could not be verified/)).toBeVisible()
    expect(screen.queryByLabelText('Administrator password')).toBeNull()
    expect(commands).toHaveLength(1)
    return
  }
  expect(await screen.findByText(/without restarting either member/)).toBeVisible()
  expect(screen.getByRole('button',{name:'Resume idle CDC'})).toBeDisabled()
  await user.type(screen.getByLabelText('Administrator password'),'mock-pass')
  await click('Resume idle CDC')
  expect(commands).toEqual([{action:'lifecyclePlan',operation:'realtimeRepair'},
    {action:'lifecycleApply',operation:'realtimeRepair',approval,adminPassword:'mock-pass'}])
})

it('pins Envoy settings to a new preview and sends no mutable settings with approval',async()=>{
  const now=Math.floor(Date.now()/1000)
  const {commands}=mount(true,false,{phase:'protected',witness:'vote',primary:'a',standby:'b',automatic:true,
    synchronous:true,entry:{phase:'ready',managed:true}},true,{at:now,heartbeat:now,writer:'a',controller:'recorded',
    term:1,holder:'a',quorum:'ready',sync:1,expected:1,voters:3})
  await screen.findByText(/10.0.0.11/)
  await menu('Envoy gateway')
  await user.selectOptions(screen.getByRole('combobox',{name:'Gateway action'}),'envoyConfigure')
  const input=screen.getByLabelText('Total timeout (s)')
  fireEvent.change(input,{target:{value:'409'}})
  expect(screen.getByRole('button',{name:'Preview changes'})).toBeDisabled()
  fireEvent.change(input,{target:{value:'520'}})
  await click('Preview changes')
  await user.type(await screen.findByLabelText('Administrator password'),'discard-me')
  fireEvent.change(input,{target:{value:'540'}})
  expect(screen.queryByLabelText('Administrator password')).toBeNull()
  await click('Preview changes')
  expect(await screen.findByText('Functions · 540s total · 160s idle')).toBeVisible()
  expect(screen.getByLabelText('Administrator password')).toHaveValue('')
  await user.type(screen.getByLabelText('Administrator password'),'mock-pass')
  await click('Stage gateway settings')
  expect(commands).toEqual([{action:'lifecyclePlan',operation:'envoyConfigure',envoyTotal:520,envoyIdle:160},
    {action:'lifecyclePlan',operation:'envoyConfigure',envoyTotal:540,envoyIdle:160},
    {action:'lifecycleApply',operation:'envoyConfigure',approval,adminPassword:'mock-pass'}])
})

it.each([['services','Upgrade database and services'],['rollback','Roll back database and services'],
  ['appsRollback','Roll back REST and Edge Runtime']])(
  'requires a fresh preview for %s', async(operation,label)=>{
    const {commands} = mount()
    await screen.findByText(/10.0.0.11/)
    await menu('Update Supabase runtime')
    await click('Preview changes')
    await screen.findByText('5 application deployments')
    await user.selectOptions(screen.getByRole('combobox',{name:'Release scope'}),operation)
    expect(screen.queryByRole('button',{name:label})).toBeNull()
    await click('Preview changes')
    await user.type(await screen.findByLabelText('Administrator password'),'mock-pass')
    await click(label)
    expect(commands).toEqual([{action:'lifecyclePlan',operation:'update'},
      {action:'lifecyclePlan',operation},{action:'lifecycleApply',operation,approval,adminPassword:'mock-pass'}])
  })


it.each(['lifecyclePlan','lifecycleApply'])('drops stale idle approval on capacity refusal during %s',async denied=>{
  const now=Math.floor(Date.now()/1000)
  const {commands}=mount(true,false,{phase:'protected',witness:'vote',primary:'a',standby:'b',automatic:true,
    synchronous:true},true,{at:now,heartbeat:now,writer:'a',controller:'recorded',
    term:1,holder:'a',quorum:'ready',sync:1,expected:1,voters:3},true,denied)
  await screen.findByText(/10.0.0.11/)
  await menu('Resume idle CDC')
  await click('Preview changes')
  if (denied==='lifecycleApply') {
    await user.type(await screen.findByLabelText('Administrator password'),'mock-pass')
    await click('Resume idle CDC')
  }
  expect(await screen.findByText(/CPU usage must be at or below 75%/)).toBeVisible()
  expect(screen.queryByLabelText('Administrator password')).toBeNull()
  expect(screen.getByRole('button',{name:'Preview changes'})).toBeEnabled()
  expect(commands).toHaveLength(denied==='lifecyclePlan'?1:2)
})

it.each(['failed','joined'])('limits witnessed singleton actions for admission %s', async phase=>{
  const now=Math.floor(Date.now()/1000)
  const {commands}=mount(true,false,{phase:'protected',witness:'vote',primary:'a',standby:'b',automatic:true,
    synchronous:true},true,{at:now,heartbeat:now,writer:'a',controller:'recorded',
    term:1,holder:'a',quorum:'ready',sync:1,expected:1,voters:3,operations:{workloads:[],signals:{},used:0,usable:30,diskFree:80,lagBytes:0,realtime:{phase:'single'}}},false,undefined,phase)
  await screen.findByText(/10.0.0.11/)
  if (phase==='failed') {
    await click('Actions')
    expect(screen.queryByRole('menuitem',{name:'Realtime cluster'})).toBeNull()
    return
  }
  await menu('Realtime cluster')
  expect(screen.getAllByRole('option').map(o=>o.textContent)).toEqual(['Inspect Realtime','Register event replay','Enable two members'])
  await user.selectOptions(screen.getByRole('combobox',{name:'Realtime action'}),'realtimePair')
  await click('Preview changes')
  expect(await screen.findByLabelText('Administrator password')).toBeVisible()
  expect(screen.getByRole('button',{name:'Enable two members'})).toBeDisabled()
  expect(commands).toEqual([{action:'lifecyclePlan',operation:'realtimePair'}])
})
