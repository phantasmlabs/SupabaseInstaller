import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { ProjectLayout } from '../project/ProjectLayout'
import { CapacityProject, HAClustersPage } from './HAClustersPage'
import { json, setupPrimary } from './haTestFixtures'

function open(path: string, fetcher: typeof fetch) {
  vi.stubGlobal('fetch', fetcher)
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  client.setQueryData(['session'], { haPreflight: true, elastic: true, compute: true,
    k3sSocial: { name: 'shop', namespace: 'other', id: 'wrong' } })
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[path]}>
    <Routes>
      <Route path="/projects/:projectId" element={<ProjectLayout />}><Route path="overview" element={<div />} /></Route>
      <Route path="/ha/clusters/:allocationId" element={<HAClustersPage />} />
      <Route path="/ha/capacity" element={<CapacityProject />} />
    </Routes>
  </MemoryRouter></QueryClientProvider>)
}

it('keeps cluster tools scoped to a verified server and loads them on demand', async () => {
  const { server, data, fetcher, writes } = setupPrimary(undefined, undefined, true)
  const base = '/api/ha/servers/' + server.id
  data.respond = async url => {
    if (url === base + '/functions') return json({ versions: [] })
    if (url === base + '/auth/login-report') return json({ days: [] })
    if (url === base + '/auth/social/wechat') return json({ gateway: 'ready', enabled: false, appId: '' })
    if (url === base + '/backup-policy') return json({ serverId: server.id, revision: 1, enabled: true,
      timeUTC: '02:00', systemId: '123', identity: 'SYSTEM_ID=123\n', timerDropIn: '[Timer]\nOnCalendar=\nOnCalendar=*-*-* 02:00:00 UTC\n' })
    return json({}, 404)
  }
  open('/ha/clusters/' + server.id, fetcher)
  await screen.findByRole('heading', { name: server.slug })
  expect(screen.queryByRole('navigation', { name: 'Cluster project' })).toBeNull()
  expect(screen.getByRole('table', { name: 'Server services' })).toBeVisible()
  expect(fetcher.mock.calls.some(([url]) => String(url).startsWith(base))).toBe(false)
  expect(writes()).toHaveLength(0)
})

it('surfaces shortfalls, preserves the target and avoids unrelated social and compute controls', async () => {
  const fetcher = vi.fn(async (url: RequestInfo | URL) => json(url === '/api/ha/elastic'
    ? { application: 'shop', namespace: 'prod', at: 123, cluster: 'east', nodes: [], events: [],
        services: [{ role: 'functions', ready: 1, desired: 3, rps: null }] }
    : { application: 'shop', namespace: 'other' }))
  open('/ha/capacity?target=prod%2Fshop', fetcher)
  expect(await screen.findByRole('alert')).toHaveTextContent('1 of 3 replicas ready')
  expect(screen.queryByRole('navigation', { name: 'Cluster project' })).toBeNull()
  expect(screen.queryByText('Compute scaling')).toBeNull()
  expect(fetcher.mock.calls.some(([url]) => String(url).includes('/auth/'))).toBe(false)
})
