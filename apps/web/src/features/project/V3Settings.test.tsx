import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import userEvent from '@testing-library/user-event'
import { render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { ProjectLayout } from './ProjectLayout'
import { AuthenticationWorkspace, SignInProvidersRoute } from '../authentication/AuthenticationWorkspace'
import { FunctionSecretsPage } from './FunctionSecretsPage'
import { ConfigurationPage } from './configuration/ConfigurationPage'
import { StudioLink } from './StudioLink'

const id = 'ha.k3s-' + 'a'.repeat(32)
it('waits for Installer maintenance without submitting settings or displaying a failed configuration', async () => {
  const client = new QueryClient({defaultOptions:{queries:{retry:false,gcTime:0}}})
  const fetcher = vi.fn(async (_path:string, init?:RequestInit) => {
    expect(init?.method ?? 'GET').toBe('GET')
    return Response.json({error:{code:'INSTALLER_MAINTENANCE',message:'Maintenance'}},{status:409})
  })
  vi.stubGlobal('fetch', fetcher)
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/'+id+'/configuration']}>
    <Routes><Route path="/projects/:projectId/configuration" element={<ConfigurationPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  expect(await screen.findByText(/Settings will refresh automatically/)).toBeVisible()
  expect(screen.queryByText(/Unable to load project configuration/)).not.toBeInTheDocument()
  expect(fetcher).toHaveBeenCalledTimes(1)
})

function open(section: string) {
  const client = new QueryClient({defaultOptions:{queries:{retry:false,gcTime:0}}})
  client.setQueryData(['session'], {haPreflight:true,k3sSocial:{id, name:'shop',namespace:'sbi-shop',studioPort:'18092'}})
  let revision = 1
  const updates: unknown[] = []
  vi.stubGlobal('fetch', vi.fn(async (url:string, init?: RequestInit) => {
    if (!String(url).endsWith('/runtime-settings')) return Response.json({}, {status:409})
    if (init?.method === 'PUT') {
      updates.push(JSON.parse(String(init.body)))
      revision++
    }
    return Response.json({revision,applied:revision,secrets:['CUSTOM_KEY'],values:{site:'https://shop.test',signup:'true',
      'network.gateway':'nginx','network.apiPort':'443','services.studio':'true',emailRate:'5',fileLimit:'5'}})
  }))
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/'+id+'/'+section]}>
    <StudioLink projectId={id} />
    <Routes><Route path="/projects/:projectId" element={<ProjectLayout />}>
      <Route path="configuration" element={<ConfigurationPage />} />
      <Route path="authentication" element={<AuthenticationWorkspace />}>
        <Route path="sign-in-providers" element={<SignInProvidersRoute />} />
      </Route>
      <Route path="functions/secrets" element={<FunctionSecretsPage />} />
    </Route></Routes>
  </MemoryRouter></QueryClientProvider>)
  return updates
}

it.each([['configuration','Project Settings'], ['authentication/sign-in-providers','Sign In / Providers'],
         ['functions/secrets','Add or replace secrets']])('retains the original V3 workspace for %s', async (section,label) => {
  open(section)
  expect(await screen.findByRole('heading',{name:label})).toBeInTheDocument()
  expect(screen.queryByText(/unable to load server configuration/i)).not.toBeInTheDocument()
  if (section === 'functions/secrets') expect(screen.getByText('CUSTOM_KEY')).toBeVisible()
})

it('uses the original confirmation flow and sends only updated function credentials to V3', async () => {
  const user = userEvent.setup()
  const updates = open('functions/secrets')
  await user.type(await screen.findByPlaceholderText('e.g. CLIENT_KEY'), 'CUSTOM_KEY')
  await user.type(screen.getByLabelText('Value for CUSTOM_KEY'), 'replacement')
  await user.click(screen.getByRole('button', {name:'Save'}))
  expect(updates).toHaveLength(0)
  await user.click(await screen.findByRole('button', {name:'Confirm and apply'}))
  await waitFor(() => expect(updates).toEqual([{key:'batch', revision:1, value:JSON.stringify({'secret:CUSTOM_KEY':'replacement'})}]))
  expect(screen.queryByText('replacement')).not.toBeInTheDocument()
})

it('exposes only the authorized controlled Worker field on the read-only cluster settings view', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const posts: unknown[] = []
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path.endsWith('/runtime-settings')) return Response.json({ revision: 5, applied: 5, secrets: [],
      values: { apiOrigin: 'https://shop.test', configurationReadOnly: 'true', workerLimitsEnabled: 'false', verifyJWT: 'true' } })
    if (path.endsWith('/worker-access')) return Response.json({ state: 'grant', revision: 3, runtime: 'ready',
      list: true, versions: true, writableFields: ['memoryLimitMb'], runtimeWrite: true, settingsRollback: false,
      change: { head: 'reviewed', revision: 5, previous: ['memoryLimitMb'],
        values: { memoryLimitMb: 150, workerTimeoutMs: 60000 }, budget: { parallelism: 1, totalMs: 90000, idleMs: 70000 } } })
    if (init?.method === 'POST') posts.push([path, JSON.parse(String(init.body))])
    return Response.json({ error: { message: 'Preflight stopped.' } }, {status:409})
  }))
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/'+id+'/configuration?section=functions']}>
    <Routes><Route path="/projects/:projectId/configuration" element={<ConfigurationPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', {name:'Edit'}))
  expect(screen.queryByRole('button', {name:'Restore value'})).not.toBeInTheDocument()
  const input = screen.getByRole('spinbutton')
  await user.clear(input)
  await user.type(input,'144')
  await client.invalidateQueries({ queryKey: ['worker-access', id] })
  await waitFor(() => expect(screen.getByRole('button', {name:'Review change'})).toBeEnabled())
  expect(screen.getByRole('spinbutton')).toHaveValue(144)
  await user.click(screen.getByRole('button',{name:'Review change'}))
  expect(await screen.findByText('Preflight stopped.')).toBeVisible()
  expect(screen.queryByLabelText('Administrator password')).not.toBeInTheDocument()
  expect(posts).toEqual([['/api/projects/'+id+'/worker-changes/plan',
    {revision:3,head:'reviewed',kind:'configure',name:'memoryLimitMb',value:'144'}]])
})

it('shows only controlled Worker fields granted for this service', async () => {
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path.endsWith('/runtime-settings')) return Response.json({ revision: 5, applied: 5, secrets: [],
      values: { apiOrigin: 'https://shop.test', configurationReadOnly: 'true', fileLimit: '50' } })
    return Response.json({ state: 'grant', revision: 3, list: true, versions: true, runtime: 'ready',
      allowed: ['auth.emailRate','realtime.maxConcurrentUsers','realtimeRecover','serviceRollback','storage.fileLimit'], writableFields: [], runtimeWrite: true,
      change: { head: 'reviewed', revision: 5, servicePrevious: ['auth.emailRate'],
        services: { 'auth.emailRate': '2', 'realtime.maxConcurrentUsers': '240', 'storage.fileLimit': '50' } } })
  }))
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/projects/'+id+'/configuration?section=storage']}>
    <Routes><Route path="/projects/:projectId/configuration" element={<ConfigurationPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  await userEvent.setup().click(await screen.findByRole('button', { name: 'Edit' }))
  expect(screen.getByText('Automatic after a verified tenant rebuild')).toBeInTheDocument()
  expect(screen.getByRole('spinbutton')).toHaveValue(50)
  expect(screen.queryByRole('button', { name: 'Restore value' })).not.toBeInTheDocument()
  expect(screen.queryByLabelText('Auth emails per hour')).not.toBeInTheDocument()
})
