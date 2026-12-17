import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { OverviewPage } from './OverviewPage'

it.each([
  ['studio.example.com', 'https://app.example.com'],
  ['bee.internal.test', 'https://internal.test'],
  ['api.stage.example.net', 'https://dashboard.example.net'],
])('opens healthy Studio at the configured server domain %s', async (domain, siteUrl) => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({
    id: 'bee', name: 'Bee', slug: 'bee', domain, siteUrl, status: 'RUNNING', health: 'HEALTHY', supabaseVersion: 'self-hosted/v0.8.0', preset: 'LIGHTWEIGHT',
    services: { database: true, gateway: true, auth: true, rest: true, studio: true, postgresMeta: true },
  }), { status: 200, headers: { 'Content-Type': 'application/json' } })))
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/overview']}><Routes><Route path="/projects/:projectId/overview" element={<OverviewPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  const studio = await screen.findByRole('link', { name: 'Open Supabase Studio' })
  expect(studio).toHaveAttribute('href', `https://${domain}`)
  expect(studio).toHaveAttribute('target', '_blank')
})

it('uses the Supabase-style overview hierarchy while keeping local project data', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({
    id: 'bee', name: 'Bee', slug: 'bee', domain: 'bee.example.com', siteUrl: 'https://example.com', status: 'RUNNING', health: 'HEALTHY', supabaseVersion: 'self-hosted/v0.8.0', preset: 'LIGHTWEIGHT', configurationRevision: 4,
    services: { database: true, gateway: true, auth: true, rest: true, studio: true, postgresMeta: true, realtime: false, storage: false, imgproxy: false, functions: false, supavisor: false, logs: false, vector: false, directDb: false },
  }), { status: 200, headers: { 'Content-Type': 'application/json' } })))
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/overview']}><Routes><Route path="/projects/:projectId/overview" element={<OverviewPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  const hero = await screen.findByTestId('project-overview-hero')
  expect(hero).toBeVisible()
  expect(within(hero).getByText('Status')).toBeVisible()
  expect(within(hero).getByText('Compute')).toBeVisible()
  expect(within(hero).queryByRole('button', { name: 'Update Supabase runtime' })).not.toBeInTheDocument()
  expect(within(hero).queryByText('Version')).not.toBeInTheDocument()
  expect(within(hero).queryByText('self-hosted/v0.8.0')).not.toBeInTheDocument()
  expect(within(hero).getByText('Primary Database')).toBeVisible()
  expect(within(hero).getByText('6 active services')).toBeVisible()
  expect(screen.getByTestId('overview-services-card')).toBeVisible()
})

it('requires confirmation before it queues an official runtime sync', async () => {
  let mutationPath = ''
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    if (init?.method === 'POST') {
      mutationPath = path
      return new Response(JSON.stringify({ projectId: 'bee', operationId: 'runtime-sync-1' }), { status: 202, headers: { 'Content-Type': 'application/json' } })
    }
    if (path === '/api/operations/runtime-sync-1') return new Response(JSON.stringify({ id: 'runtime-sync-1', projectId: 'bee', type: 'UPDATE_CONFIG', status: 'QUEUED', progress: 0 }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    return new Response(JSON.stringify({
      id: 'bee', name: 'Bee', slug: 'bee', domain: 'bee.example.com', siteUrl: 'https://example.com', status: 'RUNNING', health: 'HEALTHY', supabaseVersion: 'self-hosted/v0.8.0', preset: 'LIGHTWEIGHT',
      services: { database: true, gateway: true, auth: true, rest: true, studio: true, postgresMeta: true },
    }), { status: 200, headers: { 'Content-Type': 'application/json' } })
  }))
  const user = userEvent.setup()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/overview']}><Routes><Route path="/projects/:projectId/overview" element={<OverviewPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  await user.click(await screen.findByRole('button', { name: 'Actions' }))
  await user.click(await screen.findByRole('menuitem', { name: 'Update Supabase runtime' }))
  expect(await screen.findByRole('heading', { name: 'Sync the official Supabase runtime?' })).toBeVisible()
  expect(screen.getByText(/Database and Storage volumes are retained/)).toBeVisible()
  expect(mutationPath).toBe('')

  await user.click(screen.getByRole('button', { name: 'Sync runtime' }))
  await waitFor(() => expect(mutationPath).toBe('/api/projects/bee/runtime/sync'))
  expect(await screen.findByRole('heading', { name: 'Synchronizing Bee' })).toBeVisible()
})

it('starts a stopped server through the Actions menu', async () => {
  let mutationPath = ''
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    if (init?.method === 'POST') {
      mutationPath = path
      return new Response(JSON.stringify({ projectId: 'bee', operationId: 'operation-2' }), { status: 202, headers: { 'Content-Type': 'application/json' } })
    }
    return new Response(JSON.stringify({ id: 'bee', name: 'Bee', slug: 'bee', domain: 'bee.example.com', siteUrl: 'https://example.com', status: 'STOPPED', health: 'STOPPED', supabaseVersion: 'self-hosted/v0.8.0', preset: 'LIGHTWEIGHT', services: { database: true, gateway: true, auth: true, rest: true, studio: true, postgresMeta: true } }), { status: 200, headers: { 'Content-Type': 'application/json' } })
  }))
  const user = userEvent.setup()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/overview']}><Routes><Route path="/projects/:projectId/overview" element={<OverviewPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  await user.click(await screen.findByRole('button', { name: 'Actions' }))
  await user.click(await screen.findByRole('menuitem', { name: 'Start Project' }))

  expect(mutationPath).toBe('/api/projects/bee/start')
  expect(await screen.findByText('Starting Project')).toBeVisible()
  expect(screen.getByTestId('overview-services-card')).toHaveAttribute('data-slot', 'card')
  expect(screen.getByRole('table')).toHaveAttribute('data-slot', 'table')
})

it('cleans the selected workspace and requested caches only after confirmation', async () => {
  vi.stubGlobal('PointerEvent', MouseEvent)
  const mutations: string[] = []
  let cleanupOptions: unknown
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === 'POST') {
      mutations.push(String(input))
      cleanupOptions = JSON.parse(String(init.body))
      return Response.json({ functionLogs: 3, functionLogFiles: 1, temporaryDirectories: 2, denoCacheCleared: true, containerLogsCleared: 0, warnings: [] })
    }
    return Response.json({
      id: 'bee', name: 'Bee', slug: 'bee', domain: 'bee.example.com', status: 'RUNNING',
      health: 'HEALTHY', preset: 'LIGHTWEIGHT', services: { functions: true },
    })
  }))
  const user = userEvent.setup()
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const logsKey = ['function-logs', 'bee', 'demo']
  client.setQueryData(logsKey, { logs: ['old log'] })
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/bee/overview']}><Routes><Route path="/projects/:projectId/overview" element={<OverviewPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  await user.click(await screen.findByRole('button', { name: 'Actions' }))
  await user.click(await screen.findByRole('menuitem', { name: 'Clean project workspace' }))
  const dialog = await screen.findByRole('alertdialog', { name: 'Clean project workspace?' })
  expect(within(dialog).getByText(/for Bee/)).toBeVisible()
  expect(mutations).toEqual([])
  await user.click(within(dialog).getByRole('checkbox', { name: 'Clear the Deno dependency cache' }))
  await user.click(within(dialog).getByRole('button', { name: 'Clean workspace' }))

  expect(await screen.findByText('Cleared 3 function log entries, 1 function log file, 2 temporary directories, and the Deno cache.')).toBeVisible()
  expect(mutations).toEqual(['/api/projects/bee/workspace/cleanup'])
  expect(cleanupOptions).toEqual({ clearDenoCache: true, clearContainerLogs: false })
  expect(client.getQueryData(logsKey)).toBeUndefined()
})

it('retries a failed server from the Actions menu', async () => {
  let mutationPath = ''
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    if (init?.method === 'POST') {
      mutationPath = path
      return new Response(JSON.stringify({ projectId: 'bee', operationId: 'retry-3' }), { status: 202, headers: { 'Content-Type': 'application/json' } })
    }
    return new Response(JSON.stringify({ id: 'bee', name: 'Bee', slug: 'bee', domain: 'bee.example.com', siteUrl: 'https://example.com', status: 'FAILED', health: 'UNKNOWN', supabaseVersion: 'self-hosted/v0.8.0', preset: 'LIGHTWEIGHT', services: { database: true, gateway: true, auth: true, rest: true, studio: true, postgresMeta: true } }), { status: 200, headers: { 'Content-Type': 'application/json' } })
  }))
  const user = userEvent.setup()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/overview']}><Routes><Route path="/projects/:projectId/overview" element={<OverviewPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  await user.click(await screen.findByRole('button', { name: 'Actions' }))
  await user.click(await screen.findByRole('menuitem', { name: 'Retry Project' }))

  await waitFor(() => expect(mutationPath).toBe('/api/projects/bee/retry'))
  expect(await screen.findByText('Project retry queued')).toBeVisible()
})
