import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { AuthenticationWorkspace, SignInProvidersRoute, EmailsRoute, MultiFactorRoute, RateLimitsRoute, URLConfigurationRoute } from '../authentication/AuthenticationWorkspace'
import { FunctionSecretsPage } from '../project/FunctionSecretsPage'

it.each([
  ['functions/secrets', 'Add or replace secrets'],
  ['authentication/sign-in-providers', 'Sign In / Providers'],
  ['authentication/emails', 'Emails'],
  ['authentication/multi-factor', 'Multi-Factor Authentication'],
  ['authentication/rate-limits', 'Rate Limits'],
  ['authentication/url-configuration', 'URL Configuration'],
])('reads %s from the bound cluster without cached session metadata', async (path, label) => {
  const id = 'ha.k3s-0123456789abcdef0123456789abcdef'
  const fetcher = vi.fn(async () => Response.json({revision:3,applied:3,values:{site:'http://127.0.0.1:18089',fileLimit:'50',emailRate:'2'},secrets:[]}))
  vi.stubGlobal('fetch', fetcher)
  const client = new QueryClient()
  render(<QueryClientProvider client={client}>
    <MemoryRouter initialEntries={['/projects/'+id+'/'+path]}>
      <Routes><Route path="/projects/:projectId/functions/secrets" element={<FunctionSecretsPage />} />
        <Route path="/projects/:projectId/authentication" element={<AuthenticationWorkspace />}>
          <Route path="sign-in-providers" element={<SignInProvidersRoute />} />
          <Route path="emails" element={<EmailsRoute />} />
          <Route path="multi-factor" element={<MultiFactorRoute />} />
          <Route path="rate-limits" element={<RateLimitsRoute />} />
          <Route path="url-configuration" element={<URLConfigurationRoute />} />
        </Route></Routes>
    </MemoryRouter>
  </QueryClientProvider>)
  expect(await screen.findByRole('heading',{name:new RegExp(label),level:path.startsWith('functions') ? 2 : 1})).toBeInTheDocument()
  expect(fetcher).toHaveBeenCalledWith('/api/projects/'+id+'/runtime-settings',expect.anything())
  expect(fetcher).toHaveBeenCalledTimes(1)
})

it('submits secret edits in one revision and skips retained values', async () => {
  const { saveRuntime } = await import('./runtimeConfiguration')
  const changes: unknown[] = []
  vi.stubGlobal('fetch', vi.fn(async (_url:string, options:RequestInit) => {
    changes.push(JSON.parse(String(options.body)))
    const revision = 3 + changes.length
    return Response.json({revision,applied:revision})
  }))
  await saveRuntime('ha.k3s-test',3,{section:'functions',labels:['variables'],services:[],impact:'recreate',
    value:{defaultJwtVerification:true,variables:[
      {name:'KEEP',value:{action:'retain'}},
      {name:'NEW',value:{action:'replace',value:'example'}},
      {name:'OLD',value:{action:'remove'}},
    ]}})
  expect(changes).toEqual([{key:'batch',value:JSON.stringify({'secret:NEW':'example','secret:OLD':''}),revision:3}])
})

it('reads worker overrides and clears only the selected field at the bound revision', async () => {
  const { readConfiguration, saveRuntime } = await import('./runtimeConfiguration')
  const fetcher = vi.fn(async (_url:string, options:RequestInit) => options.method==='PUT'
    ? Response.json({revision:8,applied:8})
    : Response.json({revision:7,applied:7,secrets:[],values:{site:'https://shop.test',workerLimitsEnabled:'true',memoryLimitMb:'144',workerTimeoutMs:'90000'}}))
  vi.stubGlobal('fetch',fetcher)
  const id='ha.k3s-test'
  const state=await readConfiguration(id)
  expect(state.workerLimitsEnabled).toBe(true)
  expect(state.configuration.functions).toMatchObject({memoryLimitMb:144,workerTimeoutMs:90000})
  await saveRuntime(id,7,{section:'functions',labels:['workerTimeoutMs'],services:[],impact:'recreate',
    value:{defaultJwtVerification:true,memoryLimitMb:144,variables:[]}})
  expect(JSON.parse(String(fetcher.mock.calls[1][1].body))).toEqual({key:'batch',value:'{"workerTimeoutMs":""}',revision:7})
})
