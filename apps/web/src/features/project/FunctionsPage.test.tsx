import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom'
import { FunctionsPage } from './FunctionsPage'

it('keeps the standard page visible across tab changes without reusing a completed Worker grant', async () => {
  const id = 'ha.k3s-' + 'b'.repeat(32)
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: 5_000, retry: false } } })
  client.setQueryData(['session'], { projectCommands: false, k3sSocial: { id } })
  let finish!: (response: Response) => void
  const request = vi.fn(() => new Promise<Response>(resolve => { finish = resolve }))
  vi.stubGlobal('fetch', request)
  const page = (show: boolean) => <QueryClientProvider client={client}>
    <MemoryRouter initialEntries={['/projects/'+id+'/functions']}>
      <Routes><Route path="/projects/:projectId/functions" element={show ? <FunctionsPage /> : <p>Other tab</p>} /></Routes>
    </MemoryRouter>
  </QueryClientProvider>
  const view = render(page(true))
  expect(screen.getByRole('heading', { name: 'Edge Functions' })).toBeVisible()
  expect(screen.getByRole('status')).toHaveTextContent('Checking project Worker access')
  view.rerender(page(false))
  view.rerender(page(true))
  expect(request).toHaveBeenCalledTimes(1)
  finish(Response.json({ functions: [{name:'orders'}], access: { state: 'names', revision: 2,
    list: true, versions: false, writableFields: [], runtime: 'ready' } }))
  expect(await screen.findByText('orders')).toBeVisible()
  view.rerender(page(false))
  view.rerender(page(true))
  expect(request).toHaveBeenCalledTimes(2)
  expect(screen.queryByText('orders')).not.toBeVisible()
  finish(Response.json({ error: { message: 'Worker unavailable' } }, {status: 503}))
  expect(await screen.findByText('Worker unavailable')).toBeVisible()
  expect(screen.queryByText('orders')).not.toBeInTheDocument()
  expect(screen.queryByRole('button',{name:/deploy/i})).not.toBeInTheDocument()
})

it('navigates each managed function Actions menu to its own logs page even when Functions is disabled', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ functions: [{ name: 'api' }, { name: 'deliver-push' }], enabled: false }), { status: 200, headers: { 'Content-Type': 'application/json' } })))
  const Location = () => <p data-testid="location">{useLocation().pathname}</p>
  const renderPage = () => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/functions']}><Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /><Route path="*" element={<Location />} /></Routes></MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  renderPage()
  await user.click(await screen.findByRole('button', { name: 'Actions for api' }))
  await user.click(await screen.findByRole('menuitem', { name: 'View logs' }))
  expect(await screen.findByTestId('location')).toHaveTextContent('/projects/bee/functions/api/logs')

  renderPage()
  await user.click((await screen.findAllByRole('button', { name: 'Actions for deliver-push' })).at(-1)!)
  await user.click((await screen.findAllByRole('menuitem', { name: 'View logs' })).at(-1)!)
  expect((await screen.findAllByTestId('location')).at(-1)).toHaveTextContent('/projects/bee/functions/deliver-push/logs')
})

it('tracks a queued deployment and refreshes the function list after it succeeds', async () => {
  let functionReads = 0
  let operationReads = 0
  const requests: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    requests.push(path)
    if (init?.method === 'POST') {
      return new Response(JSON.stringify({ projectId: 'bee', operationId: 'op-deploy' }), { status: 202, headers: { 'Content-Type': 'application/json' } })
    }
    if (path === '/api/operations/op-deploy') {
      operationReads += 1
      return new Response(JSON.stringify({ id: 'op-deploy', projectId: 'bee', type: 'DEPLOY_FUNCTION', status: 'SUCCEEDED', progress: 100 }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    }
    if (path === '/api/projects/bee/functions') {
      functionReads += 1
      const functions = functionReads > 1 ? [{ name: 'hello-world', current: { sha256: 'abcdef1234567890', operationId: 'op-deploy', deployedAt: '2026-08-31T00:00:00Z' } }] : []
      return new Response(JSON.stringify({ functions, enabled: true }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    }
    throw new Error(`Unexpected request: ${path}`)
  }))
  const user = userEvent.setup()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/functions']}><Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  const archive = new File(['zip-body'], 'hello-world.zip', { type: 'application/zip' })
  await user.click(await screen.findByRole('button', { name: 'Deploy a new function' }))
  await user.click(await screen.findByRole('button', { name: 'Choose ZIP file' }))
  await user.upload(await screen.findByLabelText('Function ZIP file'), archive)
  expect(screen.getByText('hello-world.zip')).toBeVisible()
  expect(screen.getByText('ZIP archive ready to deploy')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Deploy function' }))

  await waitFor(() => expect(requests).toContain('/api/projects/bee/functions/hello-world/deploy'))
  await waitFor(() => expect(operationReads).toBeGreaterThan(0))
  await waitFor(() => expect(functionReads).toBeGreaterThan(1))
  expect(await screen.findByText('Deployment complete')).toBeVisible()
  expect(screen.getByRole('dialog')).toBeVisible()
  expect(screen.queryByLabelText('Function ZIP file')).not.toBeInTheDocument()
  expect(await screen.findByText('hello-world')).toBeVisible()

  await user.click(within(screen.getByRole('dialog')).getAllByRole('button', { name: 'Close' })[0])
  expect(screen.queryByText('Deployment complete')).not.toBeInTheDocument()
  expect(screen.queryByText('Finalizing function deployment')).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Deploy a new function' }))

  expect(await screen.findByLabelText('Function ZIP file')).toBeVisible()
})

it('does not render Functions navigation as in-page tabs', async () => {
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    if (String(input) === '/api/projects/bee/functions') return new Response(JSON.stringify({ functions: [], enabled: true }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    throw new Error(`Unexpected request: ${input}`)
  }))
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/functions']}><Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  await screen.findByText('Managed functions')
  expect(screen.queryByRole('tablist', { name: 'Functions navigation' })).not.toBeInTheDocument()
})

it('opens the deployment dialog from the page header', async () => {
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    if (String(input) === '/api/projects/bee/functions') return new Response(JSON.stringify({ functions: [], enabled: true }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    throw new Error(`Unexpected request: ${input}`)
  }))
  const user = userEvent.setup()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/functions']}><Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  await user.click(await screen.findByRole('button', { name: 'Deploy a new function' }))

  expect(await screen.findByRole('heading', { name: 'Deploy a function' })).toBeVisible()
  expect(screen.getByLabelText('Function name')).toBeVisible()
  expect(screen.getByLabelText('Function ZIP file')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Choose ZIP file' })).toBeVisible()
})

it('accepts a 25 MiB ZIP and rejects an archive one byte larger', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ functions: [], enabled: true })))
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/projects/bee/functions']}><Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes></MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', { name: 'Deploy a new function' }))
  const input = screen.getByLabelText('Function ZIP file')
  const deploy = screen.getByRole('button', { name: 'Deploy function' })
  const makeFile = (size: number) => {
    const file = new File([], 'demo.zip', { type: 'application/zip' })
    Object.defineProperty(file, 'size', { value: size })
    return file
  }
  await user.upload(input, makeFile(25 * 1024 * 1024 + 1))
  expect(screen.getByRole('alert')).toHaveTextContent('25 MiB or less')
  expect(deploy).toBeDisabled()

  await user.upload(input, makeFile(25 * 1024 * 1024))
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  expect(deploy).toBeEnabled()
})

it('opens the deployment dialog with the selected managed function name', async () => {
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    if (String(input) === '/api/projects/bee/functions') return new Response(JSON.stringify({ functions: [{ name: 'hello-world', current: { sha256: 'abcdef1234567890', operationId: 'op-deploy', deployedAt: '2026-08-31T00:00:00Z' } }], enabled: true }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    throw new Error(`Unexpected request: ${input}`)
  }))
  const user = userEvent.setup()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MemoryRouter initialEntries={['/projects/bee/functions']}><Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes></MemoryRouter></QueryClientProvider>)

  await user.click(await screen.findByRole('button', { name: 'Actions for hello-world' }))
  await user.click(await screen.findByRole('menuitem', { name: 'Deploy new version' }))

  expect(await screen.findByRole('heading', { name: 'Deploy a function' })).toBeVisible()
  expect(await screen.findByLabelText('Function name')).toHaveValue('hello-world')
})

it.each([
  ['SUCCEEDED', 'Deployment complete', true],
  ['FAILED', 'Deployment failed', false],
  ['ROLLED_BACK', 'Deployment failed', false],
  ['CANCELLED', 'Deployment cancelled', false],
] as const)('keeps %s deployment status in the dialog and refreshes only after success', async (status, title, refreshed) => {
  let listReads = 0
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === 'POST') return Response.json({ operationId: 'tracked' }, { status: 202 })
    if (String(input) === '/api/operations/tracked') {
      return Response.json({
        id: 'tracked', projectId: 'bee', type: 'DEPLOY_FUNCTION', status, progress: 100,
        errorMessage: refreshed ? undefined : 'Fixture deployment diagnostic',
      })
    }
    listReads++
    return Response.json({ functions: [], enabled: true })
  }))
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/bee/functions']}><Routes>
    <Route path="/projects/:projectId/functions" element={<FunctionsPage />} />
  </Routes></MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', { name: 'Deploy a new function' }))
  await user.upload(screen.getByLabelText('Function ZIP file'), new File(['fixture'], 'demo.zip', { type: 'application/zip' }))
  await user.click(screen.getByRole('button', { name: 'Deploy function' }))
  const dialog = screen.getByRole('dialog')
  expect(await within(dialog).findByText(title)).toBeVisible()
  if (!refreshed) expect(within(dialog).getByRole('alert')).toHaveTextContent('Fixture deployment diagnostic')
  await user.click(within(dialog).getAllByRole('button', { name: 'Close' })[0])
  expect(screen.queryByText(title)).not.toBeInTheDocument()
  expect(screen.queryByText('Fixture deployment diagnostic')).not.toBeInTheDocument()
  await waitFor(() => expect(listReads).toBe(refreshed ? 2 : 1))
  await user.click(screen.getByRole('button', { name: 'Deploy a new function' }))
  expect(await screen.findByLabelText('Function ZIP file')).toBeVisible()
})

it('separates a K3s inventory grant from deployment and removes cached rows on revocation', async () => {
  const id = 'ha.k3s-' + 'a'.repeat(32)
  let granted = true
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    expect(path).toBe('/api/projects/' + id + '/functions')
    expect(init?.method ?? 'GET').toBe('GET')
    return Response.json({
      enabled: false,
      functions: granted ? [{ name: 'orders', current: { sha256: 'a'.repeat(64), deployedAt: '2026-01-01T00:00:00Z' } }] : [],
      access: { state: granted ? 'versions' : 'revoke', revision: granted ? 2 : 3, list: granted, versions: granted,
        runtime: granted ? 'ready' : 'unknown', runtimeWrite: false, writableFields: [], functionWrite: false,
        deploy: false, rollback: false, delete: false, logs: false, variables: false, secrets: false },
    })
  }))
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/projects/'+id+'/functions']}>
    <Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  expect(await screen.findByText('orders')).toBeVisible()
  expect(screen.getByText('Ready')).toBeVisible()
  expect(screen.getByText('aaaaaaaaaaaa')).toBeVisible()
  expect(screen.queryByRole('button', {name:/deploy|actions/i})).not.toBeInTheDocument()
  expect(screen.queryByText(/Enable the Functions service/i)).not.toBeInTheDocument()
  granted = false
  await userEvent.setup().click(screen.getByRole('button', {name:'Refresh'}))
  expect(await screen.findByText('Access revoked')).toBeVisible()
  expect(screen.queryByText('orders')).not.toBeInTheDocument()
  expect(screen.queryByText(/No user functions/)).not.toBeInTheDocument()
})

it('keeps the ZIP draft through a permission check and drops approval on a different release', async () => {
  const id = 'ha.k3s-' + 'a'.repeat(32)
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  let head = 'a'.repeat(64)
  const pending: { resume?: () => void } = {}
  let pause = false
  const posts: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (init?.method === 'POST') {
      posts.push(path)
      return Response.json({ revision: 3, before: 'absent', after: 'b'.repeat(64),
        approval: 'review', expires: Date.now() / 1000 + 300, verified: false })
    }
    if (pause) await new Promise<void>(resolve => { pending.resume = resolve })
    return Response.json({ functions: [], access: { state: 'grant', revision: 4,
      deploy: true, list: true, writableFields: [], allowed: ['deploy'], change: { head, revision: 2 } } })
  }))
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/'+id+'/functions']}>
    <Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', {name:'Deploy function'}))
  expect(screen.getByText(/64 helper.*256 KiB.*768 KiB/)).toBeVisible()
  await user.type(screen.getByLabelText('Function name'), 'orders')
  const zip = new File(['test'], 'orders.zip', {type:'application/zip'})
  await user.upload(screen.getByLabelText('Function ZIP'), zip)
  await user.keyboard('{Escape}')
  pause = true
  const refresh = () => client.invalidateQueries({queryKey:['project-functions',id]})
  let finished: Promise<void>
  act(() => { finished = refresh() })
  expect(await screen.findByText(/Rechecking Worker/)).toBeVisible()
  expect(screen.getByRole('button', {name:'Review change'})).toBeDisabled()
  pause = false
  await act(async () => { pending.resume!(); await finished })
  await waitFor(() => expect(screen.getByRole('button', {name:'Review change'})).toBeEnabled())
  expect(screen.getByLabelText('Function name')).toHaveValue('orders')
  expect((screen.getByLabelText('Function ZIP') as HTMLInputElement).files?.[0]).toBe(zip)
  await user.click(screen.getByRole('button', {name:'Review change'}))
  await user.type(await screen.findByLabelText('Administrator password'), 'example')
  await act(refresh)
  expect(screen.getByRole('button',{name:'Confirm and apply'})).toBeEnabled()
  head = 'c'.repeat(64)
  await act(refresh)
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  await user.click(screen.getByRole('button', {name:'Deploy function'}))
  expect(screen.getByLabelText('Function name')).toHaveValue('')
  expect(screen.queryByLabelText('Administrator password')).not.toBeInTheDocument()
  expect(posts).toEqual(['/api/projects/'+id+'/worker-changes/plan'])
})

it('blocks oversized ZIPs locally and shows archive errors and limits without an approval', async () => {
  const id = 'ha.k3s-' + 'a'.repeat(32)
  const posts: string[] = []
  const errors: [number, string, string][] = [
    [400, 'FUNCTION_MISSING_INDEX', 'The ZIP is missing index.ts. Add a file named exactly index.ts at the ZIP root or in one folder named after the function.'],
    [400, 'FUNCTION_DUPLICATE_MODULE', 'Duplicate module "helper.ts". Keep one copy or rename the duplicate and update its imports.'],
    [400, 'FUNCTION_INVALID_MODULE_NAME', 'Invalid module name "bad name.ts". Use 1 to 63 ASCII letters, digits, underscores or hyphens followed by .ts. Do not start with a hyphen.'],
    [400, 'FUNCTION_FOLDER_MISMATCH', 'Folder name "other" does not match function name "orders". Rename the folder to "orders" or move index.ts and all helpers to the ZIP root.'],
    [400, 'FUNCTION_MIXED_LAYOUT', 'The ZIP mixes files at the root with the "orders/" folder. Put index.ts and all helpers together at the ZIP root or inside "orders/". Update relative imports to match.'],
    [400, 'FUNCTION_NESTED_DIRECTORY', 'Nested path "lib/helper.ts" is not allowed. Put index.ts and all helpers together at the ZIP root or in one folder named after the function.'],
    [413, 'FUNCTION_TOO_MANY_MODULES', 'The function ZIP contains 65 helper modules. The limit is 64 helper modules, excluding index.ts.'],
    [413, 'FUNCTION_SOURCE_TOO_LARGE', 'The uncompressed source for this function (including module names and separators) is 262145 bytes. The limit is 256 KiB (262144 bytes).'],
    [413, 'PROJECT_FUNCTIONS_TOO_LARGE', 'The combined source for all active functions after this change is 786433 bytes. The limit is 768 KiB (786432 bytes).'],
  ]
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (init?.method === 'POST') {
      const [status, code, message] = errors[posts.length]
      posts.push(path)
      return Response.json({error: {code, message}}, {status})
    }
    return Response.json({ functions: [], access: {state: 'grant', revision: 4, list: true, deploy: true,
      writableFields: [], allowed: ['deploy'], change: {head: 'a'.repeat(64), revision: 2}} })
  }))
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/projects/'+id+'/functions']}>
    <Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', {name:'Deploy function'}))
  await user.type(screen.getByLabelText('Function name'), 'orders')
  const file = screen.getByLabelText('Function ZIP')
  const review = screen.getByRole('button', {name:'Review change'})
  const upload = (bytes: number) => user.upload(file, new File([new Uint8Array(bytes)], 'orders.zip', {type:'application/zip'}))
  await upload(524289)
  expect(screen.getByText(/function ZIP is 524289 bytes.*512 KiB \(524288 bytes\)/)).toBeVisible()
  expect(review).toBeDisabled()
  expect(posts).toEqual([])
  for (const [index, [, , message]] of errors.entries()) {
    await upload(524288 - index)
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    await user.click(review)
    expect(await screen.findByText(message)).toBeVisible()
    expect(screen.getByLabelText('Function name')).toHaveValue('orders')
    expect(screen.queryByLabelText('Administrator password')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', {name:'Confirm and apply'})).not.toBeInTheDocument()
  }
  expect(posts).toEqual(Array(errors.length).fill('/api/projects/'+id+'/worker-changes/plan'))
})

it('reviews a controlled Worker rollback and sends the approval only after password confirmation', async () => {
  const id = 'ha.k3s-' + 'a'.repeat(32)
  const base = '/api/projects/' + id
  const current = { sha256: 'd'.repeat(64), deployedAt: '2026-01-02T00:00:00Z' }
  const previous = { sha256: 'c'.repeat(64), deployedAt: '2026-01-01T00:00:00Z' }
  const head = 'b'.repeat(64)
  const requests: unknown[] = []
  let done = false
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === base + '/functions') return Response.json({
      enabled: false, functions: done ? [] : [{ name: 'orders', current, previous }],
      access: done ? { state: 'revoke', runtime: 'unknown' } : {
        state: 'grant', revision: 3, list: true, versions: true, runtime: 'ready', rollback: true,
        deploy: false, runtimeWrite: false, writableFields: [], change: { head, revision: 1 },
      },
    })
    requests.push([path, JSON.parse(String(init?.body))])
    done = path.endsWith('/apply')
    return Response.json({ revision: 2, before: current.sha256, after: previous.sha256, verified: done,
      ...(!done && { approval: 'review', expires: Math.floor(Date.now()/1000)+300 }) })
  }))
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/projects/'+id+'/functions']}>
    <Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', { name: 'Roll back' }))
  expect(screen.queryByRole('button', { name: /deploy|delete/i })).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Review change' }))
  expect(await screen.findByText(previous.sha256)).toBeVisible()
  const change = { revision: 3, head, kind: 'rollback', name: 'orders', value: '' }
  expect(requests).toEqual([[base + '/worker-changes/plan', change]])
  const confirm = screen.getByRole('button', { name: 'Confirm and apply' })
  expect(confirm).toBeDisabled()
  await user.type(screen.getByLabelText('Administrator password'), 'example')
  await user.click(confirm)
  expect(await screen.findByText('Access revoked')).toBeVisible()
  expect(requests[1]).toEqual([base + '/worker-changes/apply', { ...change, approval: 'review', password: 'example' }])
  expect(screen.queryByText('orders')).not.toBeInTheDocument()
})

it('limits controlled Worker invocations and requires the exact function name before deletion', async () => {
  const id = 'ha.k3s-' + 'b'.repeat(32)
  const head = 'c'.repeat(64)
  const body = [] as Record<string, string>[]
  const release = { sha256: 'd'.repeat(64), deployedAt: '2026-01-01T00:00:00Z' }
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path.endsWith('/functions')) return Response.json({
      enabled: false, functions: [{ name: 'orders', current: release }],
      access: { state: 'grant', revision: 4, list: true, versions: true, runtime: 'ready',
        delete: true, logs: true, allowed: ['delete', 'logs'], change: { head, revision: 6, managed: true } },
    })
    if (path.endsWith('/worker-logs/orders')) return Response.json({ head, logs: [{ at: '2026-12-27T10:00:00Z', status: 204 }] })
    body.push(JSON.parse(String(init?.body)))
    return Response.json({ revision: 7, before: release.sha256, after: 'absent', verified: false,
      approval: 'review', expires: Math.floor(Date.now() / 1000) + 300 })
  }))
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/projects/'+id+'/functions']}>
    <Routes><Route path="/projects/:projectId/functions" element={<FunctionsPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', { name: 'View logs' }))
  expect(await screen.findByText('HTTP 204')).toBeVisible()
  await user.keyboard('{Escape}')
  await user.click(await screen.findByRole('button', { name: 'Delete function' }))
  await user.click(screen.getByRole('button', { name: 'Review change' }))
  await user.type(await screen.findByLabelText('Administrator password'), 'local-only')
  const confirm = screen.getByRole('button', { name: 'Confirm and apply' })
  expect(confirm).toBeDisabled()
  await user.type(screen.getByLabelText('Type orders to confirm'), 'orders')
  expect(confirm).toBeEnabled()
  expect(body).toEqual([{ revision: 4, head, name: 'orders', kind: 'delete', value: '' }])
})
