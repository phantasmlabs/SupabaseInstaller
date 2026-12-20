import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { HANodesPage } from './HANodesPage'

const fingerprint='SHA256:'+'a'.repeat(43)
const server={host:'10.0.0.12',port:22,user:'root',origin:'https://shop.example.com',name:'shop',fingerprint}
const plan={...server,phase:'planned',approval:'b'.repeat(64),expires:Math.floor(Date.now()/1000)+60}
const endpoint='/api/host/ssh-deploy'
function mount(projects:object[]=[], session:object={sshDeploy:true},ready=true) {
  const commands:object[]=[]
  const client=new QueryClient()
  client.setQueryData(['session'],session)
  const state={ready,busy:false,projects}
  const fetcher=vi.fn(async (path:string,init:RequestInit)=>{
    if(path==='/api/nodes')return Response.json({nodes:[]})
    if(path==='/api/projects/ha.k3s-one')return Response.json({health:'HEALTHY',services:{rest:true}})
    if(path==='/api/host/aliyun')return Response.json({connected:true,region:'cn-hangzhou',inventoryOnly:true,hosts:[{name:'CloudHost',id:'i-1',zone:'cn-hangzhou-h',ip:'10.0.0.12'}]})
    expect(path).toBe(endpoint)
    if(init.method==='POST'){
      const req=JSON.parse(String(init.body))
      commands.push(req)
      if(req.action==='fingerprint') return Response.json({fingerprint})
      if(req.action==='plan') state.projects=[plan]
      if(req.action==='apply') state.projects=[{...server,phase:'installing'}]
    }
    return Response.json(state)
  })
  vi.stubGlobal('fetch',fetcher)
  render(<MemoryRouter><QueryClientProvider client={client}><HANodesPage /></QueryClientProvider></MemoryRouter>)
  return {client,fetcher,commands}
}
const user=userEvent.setup()
const button=(name:string)=>screen.getByRole('button',{name})
const click=(name:string)=>user.click(button(name))
const set=(label:string,value:string)=>fireEvent.change(screen.getByLabelText(label),{target:{value}})
const upload=()=>user.upload(screen.getByLabelText(/SSH private key/),new File(['test-credential'],'test.pem'))

it('keeps existing nodes, SSH servers, cloud hosts and local project together without a write',async()=>{
  const {commands}=mount([{...server,phase:'installed'}],{sshDeploy:true,aliyun:true,haPreflight:true,k3sSocial:{id:'ha.k3s-one',name:'Local'}})
  expect(await screen.findByText('CloudHost')).toBeVisible()
  expect(await screen.findByText('Installed')).toBeVisible()
  expect(await screen.findByText('HEALTHY')).toBeVisible()
  expect(screen.getByText('No registered nodes yet.')).toBeVisible()
  expect(button('Invite node')).toBeVisible()
  expect(screen.queryByText('Use existing ECS')).toBeNull()
  expect(commands).toEqual([])
})
it('requires independent host confirmation and a separate deployment approval, keeping credentials out of the cache',async()=>{
  const {commands,client}=mount()
  await click('Deploy via SSH')
  set('Server IPv4',server.host)
  set('Project name',server.name)
  set('HTTPS origin',server.origin)
  expect(button('Preview installation')).toBeDisabled()
  await click('Check fingerprint')
  await screen.findByText(fingerprint)
  set('SSH port','23')
  expect(button('Preview installation')).toBeDisabled()
  set('SSH port','22')
  await click('Check fingerprint')
  await user.click(await screen.findByRole('checkbox',{name:/independently/}))
  await upload()
  await click('Preview installation')
  await screen.findByText('Plan ready')
  expect(commands[2]).toEqual({action:'plan',...server,privateKey:'test-credential'})
  expect(commands).toHaveLength(3)
  await upload()
  await click('Deploy')
  expect(commands).toHaveLength(3)
  await user.click(screen.getByRole('checkbox',{name:/Install K3s/}))
  await click('Deploy')
  await screen.findByText('Installing')
  expect(commands[3]).toEqual({action:'apply',name:server.name,approval:plan.approval,privateKey:'test-credential'})
  expect(JSON.stringify(client.getQueriesData({}))).not.toContain('test-credential')
  expect(client.getMutationCache().getAll()).toHaveLength(0)
})
it('can check a deployed server with a fresh credential',async()=>{
  const {commands}=mount([{...server,phase:'installed'}])
  await screen.findByText('Installed')
  await upload()
  await click('Check health')
  await waitFor(()=>expect(commands).toEqual([{action:'inspect',name:'shop',privateKey:'test-credential'}]))
})
it('does not offer deployment without a usable offline package',async()=>{
  mount([plan],{sshDeploy:true},false)
  expect(await screen.findByText('Deploy')).toBeDisabled()
})
it('keeps expired plans read-only',async()=>{
  mount([{...plan,expires:1}])
  expect(await screen.findByText('Plan expired')).toBeVisible()
  expect(screen.queryByText('Deploy')).toBeNull()
})
it('does not request deployment credentials while password rotation is required',()=>{
  const {fetcher}=mount([],{sshDeploy:true,mustChangePassword:true})
  expect(fetcher).not.toHaveBeenCalled()
  expect(screen.queryByText('Deploy via SSH')).toBeNull()
})
it('passes project S3 credentials only in a one-shot installation preview',async()=>{
  const {commands,client}=mount()
  await click('Deploy via SSH')
  set('Server IPv4',server.host)
  set('Project name',server.name)
  set('HTTPS origin',server.origin)
  await click('Check fingerprint')
  await user.click(await screen.findByRole('checkbox',{name:/independently/}))
  await upload()
  await user.click(screen.getByRole('checkbox',{name:/Enter S3/}))
  set('Storage endpoint','https://oss.example.com')
  set('Bucket','private-shop')
  set('Storage region','cn-hangzhou')
  set('Access key ID','access-example')
  set('Secret access key','private-example')
  await click('Preview installation')
  await screen.findByText('Plan ready')
  expect(commands[1]).toMatchObject({action:'plan',s3:{endpoint:'https://oss.example.com',bucket:'private-shop',region:'cn-hangzhou',accessKeyId:'access-example',secretAccessKey:'private-example'}})
  expect(JSON.stringify(client.getQueriesData({}))).not.toContain('private-example')
  expect(screen.queryByLabelText('Secret access key')).toBeNull()
})
it('prefills a private ECS address from read-only inventory and verifies it over SSH only',async()=>{
  const {commands,fetcher}=mount([],{sshDeploy:true,aliyun:true})
  await click('Deploy via SSH')
  const select=await screen.findByLabelText('Existing ECS (optional)')
  await user.selectOptions(select,'i-1')
  expect(screen.getByLabelText('Server IPv4')).toHaveValue('10.0.0.12')
  expect(screen.getByText(/uses SSH authorization/)).toBeVisible()
  expect(commands).toHaveLength(0)
  await click('Check fingerprint')
  await screen.findByText(fingerprint)
  expect(commands).toEqual([{action:'fingerprint',host:'10.0.0.12',port:22}])
  set('Server IPv4','10.0.0.23')
  expect(select).toHaveValue('')
  expect(button('Preview installation')).toBeDisabled()
  expect(fetcher.mock.calls.filter(([path])=>path==='/api/host/aliyun').map(([,init])=>init.method)).toEqual([undefined])
})

it('offers only unbound running private instances and opens the selected SSH form without contacting the host',async()=>{
  const client=new QueryClient()
  client.setQueryData(['session'],{projectServers:true,haPreflight:true,aliyun:true,k3sSocial:{id:'one',name:'Primary',cluster:'east'}})
  const calls=vi.fn(async(path:string,init:RequestInit)=>{
    expect(init.method).not.toBe('POST')
    if(path==='/api/nodes')return Response.json({nodes:[]})
    if(path==='/api/projects/one')return Response.json({health:'HEALTHY',services:{rest:true}})
    if(path==='/api/projects/one/servers')return Response.json({cluster:'east',ssh:true,nodes:[
      {name:'ctrl',control:true,ip:'10.0.0.1',ready:true},{name:'worker',ip:'10.0.0.2',ready:true},
    ]})
    expect(path).toBe('/api/host/aliyun')
    return Response.json({connected:true,singleOnly:true,region:'cn-hangzhou',inventory:[1,2,3,4].map(i=>({
      id:'i-'+i,name:'cloud-'+i,status:i===3?'Stopped':'Running',ip:'10.0.0.'+i,zone:'cn-hangzhou-h',
    }))})
  })
  vi.stubGlobal('fetch',calls)
  render(<MemoryRouter><QueryClientProvider client={client}><HANodesPage/></QueryClientProvider></MemoryRouter>)
  await screen.findByText('Already joined')
  expect(screen.getByText('Not running')).toBeVisible()
  await click('Join project')
  const ip=screen.getByLabelText('Server IPv4')
  expect(ip).toHaveValue('10.0.0.4')
  expect(ip).toHaveAttribute('readonly')
  expect(calls.mock.calls.every(([,init])=>init.method!=='POST')).toBe(true)
})
