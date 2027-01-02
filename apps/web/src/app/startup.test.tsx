import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { RouterProvider } from 'react-router-dom'
import { createAppRouter } from './router'

function start(path: string, authorized: boolean) {
  const calls: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    calls.push(url)
    if (url === '/api/session') return authorized
      ? Response.json({ username: 'test', csrfToken: 'test-token', role: 'admin', mustChangePassword: false })
      : Response.json({}, { status: 401 })
    if (url === '/api/setup/status') return Response.json({ required: false })
    if (url === '/api/projects') return Response.json({ projects: [] })
    if (url === '/api/host/resources') return Response.json({}, { status: 503 })
    throw new Error('Unexpected request')
  }))
  window.history.replaceState({}, '', path)
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: 5000, retry: false } } })
  const router = createAppRouter(client)
  const view = render(<QueryClientProvider client={client}><RouterProvider router={router}/></QueryClientProvider>)
  return { calls, dispose: () => { view.unmount(); router.dispose(); client.clear(); window.history.replaceState({}, '', '/') } }
}

it('checks the session once before protected data on a cold dashboard', async () => {
  const { calls, dispose } = start('/projects', true)
  try {
    expect(await screen.findByText('No projects yet', {}, { timeout: 5000 })).toBeVisible()
    expect(calls[0]).toBe('/api/session')
    expect(calls.filter(x => x === '/api/session')).toHaveLength(1)
    expect(calls.filter(x => x === '/api/projects')).toHaveLength(1)
  } finally { dispose() }
})

it.each(['/projects', '/projects/bee/configuration', '/projects/bee/functions', '/login'])(
  'never fetches private project data without a session on %s', async path => {
    const { calls, dispose } = start(path, false)
    try {
      expect(await screen.findByLabelText('Username', {}, { timeout: 5000 })).toBeVisible()
      expect(calls).toEqual(path === '/login' ? ['/api/setup/status'] : ['/api/session', '/api/setup/status'])
    } finally { dispose() }
  })
