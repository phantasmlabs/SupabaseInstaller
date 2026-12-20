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
