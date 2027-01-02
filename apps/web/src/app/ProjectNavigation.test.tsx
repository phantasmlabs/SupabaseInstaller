import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { AppShell } from './AppShell'
import { hasBackupTab, projectSection, projectTabs } from './projectTabs'
import { AuthenticationWorkspace } from '../features/authentication/AuthenticationWorkspace'
import { ConfigurationPage } from '../features/project/configuration/ConfigurationPage'
import { ProjectLayout } from '../features/project/ProjectLayout'

const id = 'ha.k3s-' + 'a'.repeat(32)
const base = '/api/projects/' + id
const sample = {cluster:'east', busy:false, nodes:[{name:'alpha', ip:'10.0.0.1', ready:true}]}

function mount(read: () => Promise<Response>, configuration?: () => Promise<Response>, projectCommands?: boolean, section = 'overview') {
  const client = new QueryClient({defaultOptions:{queries:{retry:false,staleTime:5000}}})
  client.setQueryData(['session'], {clusterEdition:true, projectServers:true, projectCommands,
    k3sSocial:{id, name:'shop', namespace:'shop-prod', cluster:'east', api:'https://shop.example'}})
  const requests: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (url:string, init:RequestInit) => {
    requests.push((init.method ?? 'GET') + ' ' + url)
    if (configuration && url === base+'/runtime-settings') return configuration()
    if (url === base+'/servers') return read()
    if (url === base+'/services') return Response.json({services:{rest:true}})
    return Response.json({projects:[]})
  }))
  const view = render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/'+id+'/'+section]}>
    <Routes><Route element={<AppShell />}><Route path="/projects/:projectId" element={<ProjectLayout />}>
      <Route path="overview" element={null}/>
      <Route path="backups" element={<h1>Backup history</h1>}/>
      <Route path="infrastructure" element={null}/>
      <Route path="functions" element={<h1>Functions</h1>}/>
      <Route path="configuration" element={configuration ? <ConfigurationPage /> : <h1>Settings</h1>}/>
      <Route path="authentication" element={<AuthenticationWorkspace />}>
        <Route path="sign-in-providers" element={<h1>Providers</h1>}/>
      </Route>
    </Route></Route></Routes>
  </MemoryRouter></QueryClientProvider>)
  return {client,requests,...view}
}

const benchmark = import.meta.env.VITE_TAB_BENCH === '1'
const click = (name:string) => fireEvent.click(screen.getByRole('link',{name}))
it('reuses a verified sample when returning to the same project', async () => {
  const {requests} = mount(async () => {
    if (benchmark) await new Promise(resolve => setTimeout(resolve, 450))
    return Response.json(sample)
  })
  await screen.findByRole('region',{name:'Node topology'}, {timeout:3000})
  const times = []
  for (const tab of ['Edge Functions','Project Settings','Edge Functions']) {
    click(tab)
    expect(screen.queryByRole('region',{name:'Node topology'})).toBeNull()
    if (benchmark) await new Promise(resolve => setTimeout(resolve, 15))
    const start = performance.now()
    click('Project Overview')
    await screen.findByRole('region',{name:'Node topology'})
    times.push(Math.round(performance.now()-start))
  }
  if (benchmark) console.info('return ms',times,requests)
  expect(requests.every(r => r.startsWith('GET '+base+'/'))).toBe(true)
  expect(requests.filter(r=>r.endsWith('/servers'))).toHaveLength(1)
})

it('keeps a single in-flight read during tab changes and releases it on exit', async () => {
  let finish!: (r:Response) => void
  const response = new Promise<Response>(resolve => { finish = resolve })
  const {requests,client,unmount} = mount(() => response)
  await waitFor(() => expect(requests).toContain('GET '+base+'/servers'))
  for (const tab of ['Project Settings','Edge Functions','Project Settings']) {
    click(tab)
    click('Project Overview')
  }
  finish(Response.json(sample))
  await screen.findByRole('region',{name:'Node topology'})
  expect(requests.filter(r=>r.endsWith('/servers'))).toHaveLength(1)
  unmount()
  await waitFor(() => expect(client.getQueryData(['project-servers',id])).toBeUndefined())
})

it('retains read-only topology while a stale sample is being rechecked, then fails closed', async () => {
  let finish!: (r:Response) => void
  const read = vi.fn().mockResolvedValueOnce(Response.json(sample))
    .mockImplementationOnce(() => new Promise<Response>(resolve => { finish = resolve }))
  const {client} = mount(read)
  await screen.findByRole('region',{name:'Node topology'})
  click('Edge Functions')
  await client.invalidateQueries({queryKey:['project-servers',id]})
  expect(read).toHaveBeenCalledTimes(1)
  click('Project Overview')
  expect(await screen.findByText('Refreshing server inventory…')).toBeVisible()
  expect(screen.getByRole('region',{name:'Node topology'})).toBeVisible()
  expect(screen.queryByRole('button',{name:'Actions'})).toBeNull()
  finish(Response.json({...sample, cluster:'west'}))
  await screen.findByText('Live server inventory unavailable.')
  expect(screen.queryByRole('region',{name:'Node topology'})).toBeNull()
})

it('does not show a fresh sample after a cluster binding change', async () => {
  const {client} = mount(async () => Response.json(sample))
  await screen.findByRole('region',{name:'Node topology'})
  click('Project Settings')
  client.setQueryData(['session'], {clusterEdition:true,projectServers:true,
    k3sSocial:{id, name:'shop', namespace:'shop-prod', cluster:'west'}})
  click('Project Overview')
  await screen.findByText('Live server inventory unavailable.')
  expect(screen.queryByRole('region',{name:'Node topology'})).toBeNull()
})

it('selects exactly one section irrespective of trailing slashes and nested resource names', () => {
  const keys = projectTabs.map(tab => tab.path)
  expect(new Set(keys).size).toBe(keys.length)
  for (const tab of keys) {
    for (const suffix of ['', '/', '//']) {
      expect(projectSection('/'+tab+suffix)).toBe(tab)
      expect(projectSection('/functions/'+tab+'/logs'+suffix)).toBe('functions')
      expect(projectSection('/authentication/'+tab+suffix)).toBe('authentication')
      expect(projectSection('/'+tab+'-other'+suffix)).toBeUndefined()
    }
  }
})

it('keeps secondary navigation interactive while sharing one settings read across tabs', async () => {
  let finish!: (r:Response) => void
  const configuration = vi.fn(() => new Promise<Response>(resolve => { finish = resolve }))
  const {requests} = mount(async () => Response.json(sample), configuration)
  await screen.findByRole('region',{name:'Node topology'})
  const auth = screen.getByRole('link',{name:'Authentication'})
  fireEvent.focus(auth)
  fireEvent.pointerEnter(auth)
  expect(configuration).not.toHaveBeenCalled()
  click('Authentication')
  const nav = screen.getByRole('navigation',{name:'Authentication navigation'})
  expect(nav).toBeVisible()
  click('Project Settings')
  expect(screen.getByRole('navigation',{name:'Project settings navigation'})).toBeVisible()
  finish(Response.json({revision:7, applied:7, values:{site:'https://shop.example'},secrets:[]}))
  await screen.findByText('Revision 7')
  click('Authentication')
  expect(screen.getByRole('heading',{name:'Providers'})).toBeVisible()
  expect(configuration).toHaveBeenCalledTimes(1)
  expect(requests.every(r => r.startsWith('GET '+base+'/'))).toBe(true)
})

it('returns to the applied read-only configuration without queuing another inspection, and honors invalidation', async () => {
  let revision = 7
  const read = vi.fn(async () => Response.json({revision, applied: revision, secrets: [],
    values:{site:'https://shop.example', configurationReadOnly:'true', workerLimitsEnabled:'false'}}))
  const {client} = mount(async () => Response.json(sample), read)
  await screen.findByRole('region',{name:'Node topology'})
  click('Project Settings')
  await screen.findByText('Revision 7')
  const queryKey = ['project-configuration', id]
  click('Edge Functions')
  client.setQueryData(queryKey, client.getQueryData(queryKey), {updatedAt:Date.now()-15_000})
  click('Authentication')
  expect(screen.getByRole('heading',{name:'Providers'})).toBeVisible()
  click('Project Settings')
  expect(screen.getByText('Revision 7')).toBeVisible()
  expect(read).toHaveBeenCalledTimes(1)
  revision++
  await client.invalidateQueries({queryKey})
  expect(await screen.findByText('Revision 8')).toBeVisible()
  expect(read).toHaveBeenCalledTimes(2)
})

it('uses only bound observations and retires direct backup links on the standard Worker', async () => {
  const {requests} = mount(async () => Response.json({...sample, health:{
    at:Math.floor(Date.now()/1000),writer:'alpha',operations:{signals:{},lagBytes:null,workloads:[
      {name:'shop-rest',desired:2,pods:[]}, {name:'shop-storage',desired:0,pods:[]},
      {name:'other-auth',desired:1,pods:[]},
    ]},
  }}), undefined, false, 'backups')
  await screen.findByRole('region',{name:'Node topology'})
  expect(screen.queryByRole('link',{name:'Backups'})).toBeNull()
  expect(screen.queryByText('Backup history')).toBeNull()
  expect(screen.getByText('Postgres database').closest('tr')).toHaveTextContent('Enabled')
  expect(screen.getByText('REST API').closest('tr')).toHaveTextContent('Enabled')
  fireEvent.click(screen.getByText(/Live workloads ·/))
  expect(screen.getByText('shop-rest · 0/2 ready')).toBeVisible()
  expect(screen.getByText('Storage').closest('tr')).toHaveTextContent('Disabled')
  expect(screen.getByText('Authentication', {selector:'td'}).closest('tr')).toHaveTextContent('Not reported')
  expect(screen.getByText('API gateway').closest('tr')).toHaveTextContent('Not reported')
  click('Edge Functions')
  click('Project Overview')
  await screen.findByRole('region',{name:'Node topology'})
  expect(requests.filter(r=>r.endsWith('/servers'))).toHaveLength(1)
  expect(requests.some(r=>/\/(services|backups)$/.test(r))).toBe(false)
})

it.each([true, undefined])('preserves the command Worker and older sessions (%s)', async projectCommands => {
  const {requests} = mount(async () => Response.json(sample), undefined, projectCommands)
  await screen.findByRole('region',{name:'Node topology'})
  expect(requests).toContain('GET '+base+'/services')
  click('Backups')
  expect(screen.getByText('Backup history')).toBeVisible()
})

it('does not route backup controls to read-only projections or unbound projects', () => {
  for (const key of ['ha.monitor-shop', 'ha.recovery-shop', id]) expect(hasBackupTab(key)).toBe(false)
  for (const key of ['shop', 'ha.'+'a'.repeat(32)]) expect(hasBackupTab(key)).toBe(true)
})
