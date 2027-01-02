import { QueryClient } from '@tanstack/react-query'
import { functionsQuery, projectsQuery, resourcesQuery, settingsQuery, startWorkspaceRead } from './workspace'

afterEach(() => vi.unstubAllGlobals())

function navigation(projectId = 'bee', search = '') {
  return { params: { projectId }, request: new Request('https://example.org/projects/' + projectId + search), context: {} }
}

it('does not start reads for unauthenticated, restricted, cancelled or redirected navigation', () => {
  const fetch = vi.fn()
  vi.stubGlobal('fetch', fetch)
  const client = new QueryClient()
  const load = startWorkspaceRead(client, 'settings')
  load(navigation())
  for (const role of ['viewer', 'auditor', 'recovery', 'enrollment', 'admin']) {
    client.setQueryData(['session'], { role, mustChangePassword: role === 'admin' })
    for (const page of ['projects', 'settings', 'functions'] as const) startWorkspaceRead(client, page)(navigation())
  }
  client.setQueryData(['session'], { role: 'admin' })
  load(navigation('ha.k3s-foo'))
  load(navigation('bee', '?section=oauth'))
  const cancelled = navigation()
  cancelled.request = new Request(cancelled.request.url, { signal: AbortSignal.abort() })
  load(cancelled)
  expect(fetch).not.toHaveBeenCalled()
  client.clear()
})

it('shares in-flight and fresh reads with each page and isolates project IDs', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: 5000, retry: false } } })
  client.setQueryData(['session'], { role: 'admin' })
  const fetch = vi.fn(async () => new Response('{}'))
  vi.stubGlobal('fetch', fetch)
  for (const page of ['projects', 'settings', 'functions'] as const) {
    expect(startWorkspaceRead(client, page)(navigation())).toBeNull()
  }
  expect(fetch).toHaveBeenCalledTimes(4)
  await Promise.all([client.fetchQuery(settingsQuery('bee')), client.fetchQuery(functionsQuery('bee')),
    client.fetchQuery(projectsQuery), client.fetchQuery(resourcesQuery)])
  expect(fetch).toHaveBeenCalledTimes(4)
  startWorkspaceRead(client, 'functions')(navigation())
  expect(fetch).toHaveBeenCalledTimes(4)
  await client.fetchQuery(functionsQuery('second'))
  expect(fetch).toHaveBeenCalledTimes(5)
  client.clear()
})
