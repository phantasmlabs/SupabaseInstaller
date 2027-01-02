import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { AliyunPage } from './AliyunPage'

const project = {
  name:'shop', mode:'single', origin:'https://shop.example.com', region:'cn-hangzhou', zone:'cn-hangzhou-h',
  instanceType:'ecs.u1-c1m2.large', diskGiB:100, maxWorkers:1, budgetCents:230, fixedCents:57,
  hourlyCents:57, peakCents:114, nodes:['data-a'], approval:'a'.repeat(64),
  expires: Math.floor(Date.now()/1000)+900, stage:'planned',
}
const connected = { connected:true, busy:false, accountId:'123', region:project.region, projects:[],
  hosts:[{ id:'i-abc', name:'TestServer', zone:project.zone, ip:'10.1.1.2' }] }

function mount(state: object, session = {aliyun:true, mustChangePassword:false}) {
  const client = new QueryClient()
  client.setQueryData(['session'],session)
  const commands: object[] = []
  const fetcher = vi.fn(async (path: string, init: RequestInit) => {
    expect(path).toBe('/api/host/aliyun')
    if (init.method === 'POST') commands.push(JSON.parse(String(init.body)))
    return Response.json(state)
  })
  vi.stubGlobal('fetch',fetcher)
  render(<MemoryRouter><QueryClientProvider client={client}><AliyunPage /></QueryClientProvider></MemoryRouter>)
  return {commands,fetcher}
}
const click = (name:string) => fireEvent.click(screen.getByRole('button',{ name }))
const fill = (name:string,value:string) => fireEvent.change(screen.getByLabelText(name),{target:{value}})

it('never probes a disabled installation', () => {
  expect(mount({}, {aliyun:false,mustChangePassword:false}).fetcher).not.toHaveBeenCalled()
})
it('blocks deployment until mandatory password rotation', () => {
  expect(mount({}, {aliyun:true,mustChangePassword:true}).fetcher).not.toHaveBeenCalled()
  expect(screen.getByRole('alert')).toHaveTextContent('Change your password')
})
it('connects with a server-side RAM identity only', async () => {
  const {commands} = mount({connected:false,busy:false,projects:[]})
  await screen.findByText('Connect RAM')
  click('Connect RAM')
  await waitFor(() => expect(commands).toEqual([{action:'connect',region:'cn-hangzhou'}]))
})
it('only previews a plan on an existing ECS instance',async () => {
  const {commands} = mount(connected)
  await screen.findByText('Preview plan')
  expect(screen.queryByText('Create new ECS')).toBeNull()
  fill('Existing server','i-abc')
  fill('Project name','shop')
  fill('HTTPS origin',project.origin)
  click('Preview plan')
  await waitFor(() => expect(commands).toEqual([{
    action:'plan', name:'shop', origin:project.origin, region:project.region, instanceType:project.instanceType,
    diskGiB:100, maxWorkers:0, budgetCents:0, mode:'single', existing:'i-abc',
  }]))
})
const existing = {...project,existing:'i-abc',nodes:[],maxWorkers:0,peakCents:0,fixedCents:0,budgetCents:0}
it('requires explicit cost confirmation and submits only the reviewed digest and name', async () => {
  const {commands} = mount({...connected,projects:[existing]})
  expect(await screen.findByText('Deploy')).toBeDisabled()
  expect(screen.getByText(/I approve deployment on i-abc/)).toBeVisible()
  fireEvent.click(screen.getByRole('checkbox'))
  click('Deploy')
  await waitFor(() => expect(commands).toEqual([{action:'apply',name:'shop',approval:project.approval}]))
})
it('displays old plans without allowing purchases or retries', async () => {
  mount({...connected, projects:[{...project,mode:'elastic',stage:'base'}]})
  expect(await screen.findByText(/Read-only deployment record/)).toBeVisible()
  expect(screen.queryByText('Resume deployment')).toBeNull()
  expect(screen.getByText(/Elastic HA/)).toBeVisible()
})
it('blocks expired plans for existing servers', async () => {
  mount({...connected,projects:[{...existing,expires:1}]})
  expect(await screen.findByText('Deploy')).toBeDisabled()
  expect(screen.queryByRole('checkbox')).toBeNull()
})
it('prevents duplicate apply during deployment', async () => {
  mount({...connected,projects:[existing],busy:true,action:'apply',target:'shop'})
  expect(await screen.findByRole('status')).toHaveTextContent('Deploying resources')
  expect(screen.getByText('Preview plan')).toBeDisabled()
})
it('reads live health and requests only the confirmed REST restart', async () => {
  const {commands} = mount({...connected,projects:[{...project,stage:'installed',health:{
    checkedAt:1,nodes:2,readyNodes:2,services:[{name:'REST',ready:1,desired:2}],workers:1,maxWorkers:1,issues:[],
  }}]})
  await screen.findByText('REST · 1/2')
  click('Check health')
  await waitFor(() => expect(commands).toEqual([{action:'inspect',name:'shop'}]))
  await waitFor(() => expect(screen.getByText('Restart REST')).toBeEnabled())
  click('Restart REST')
  expect(commands).toHaveLength(1)
  click('Confirm REST restart')
  await waitFor(() => expect(commands[1]).toEqual({action:'restart',name:'shop',approval:project.approval}))
})

it('allows plans without activation or restart on a preview-only connection',async()=>{
  const {commands}=mount({...connected,planOnly:true,projects:[project,{...project,name:'live',stage:'installed'}]})
  expect(await screen.findByText('Restart REST')).toBeDisabled()
  expect(screen.queryByText('Deploy')).toBeNull()
  expect(screen.getByText('Preview plan')).toBeEnabled()
  expect(screen.queryByRole('checkbox')).toBeNull()
  expect(commands).toEqual([])
})

it('keeps purchase-only connections read-only', async () => {
  mount({...connected,singleOnly:true})
  expect(await screen.findByText('View servers')).toBeVisible()
  expect(screen.queryByText('Preview plan')).toBeNull()
})

it('dismisses a disconnect without sending anything and requires explicit re-confirmation', async () => {
  const {commands} = mount(connected)
  await screen.findByText('Disconnect')
  click('Disconnect')
  expect(await screen.findByRole('alertdialog')).toHaveTextContent(/continue running and billing/)
  click('Cancel')
  expect(commands).toEqual([])
  click('Disconnect')
  click('Disconnect account')
  await waitFor(() => expect(commands).toEqual([{action:'disconnect'}]))
})
