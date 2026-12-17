import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { inventory, json, mount, setupPrimary } from './haTestFixtures'
import { HANodesPage } from './HANodesPage'

function nodesPage(fetcher: typeof fetch, enabled = true) {
  vi.stubGlobal('fetch', fetcher)
  const client = new QueryClient()
  client.setQueryData(['session'], { haPreflight: enabled })
  render(<QueryClientProvider client={client}><MemoryRouter><HANodesPage /></MemoryRouter></QueryClientProvider>)
  return { user: userEvent.setup(), client }
}

it('keeps cluster management and resource reads closed on standalone', () => {
  const fetcher = vi.fn()
  mount(fetcher, false, false, true)
  nodesPage(fetcher, false)
  expect(screen.getAllByRole('heading', { name: 'Page not found' })).toHaveLength(2)
  expect(fetcher).not.toHaveBeenCalled()
})

it('shows per-seat receipts and links to the existing lab controls without starting services', async () => {
  const { primary, data, server, writes, user, fetcher } = setupPrimary(undefined, undefined, true)
  data.primaries = [primary]
  data.standbys = [{ ...primary, primaryId: primary.id, id: '5'.repeat(32), seat: 'B', nodeId: 'node-b' }]
  data.apps = [{ ...data.standbys[0], id: '6'.repeat(32), rest: 1, functions: 1 }]
  mount(fetcher, true, false, true)
  const table = within(await screen.findByRole('table', { name: 'Seat progress for team-1' }))
  expect(await table.findByText('running · REST × 1 · Functions × 1')).toBeVisible()
  expect(table.getAllByText('verified')).toHaveLength(6)
  expect(table.getAllByText('started')).toHaveLength(3)
  expect(table.getAllByText('running')).toHaveLength(2)
  const link = screen.getByRole('link', { name: 'Manage allocation' })
  expect(link).toHaveAttribute('href', '#allocation-' + server.id)
  expect(document.getElementById('allocation-' + server.id)).toBeInTheDocument()
  expect(screen.getByRole('link', { name: 'Backups' })).toHaveAttribute('href', '/ha/backups')
  expect(screen.getByRole('link', { name: 'Nodes' })).toHaveAttribute('href', '/ha/nodes')
  expect(screen.getByRole('button', { name: 'Start or resume HA lab' })).toBeVisible()
  data.appStatus = 503
  await user.click(screen.getByRole('button', { name: 'Refresh clusters' }))
  await screen.findByText(/Some receipts are unavailable/)
  expect(table.queryByText(/REST ×/)).toBeNull()
  expect(writes()).toHaveLength(0)
})

it('polls each online generation independently and drops the previous sample on re-enrollment', async () => {
  const nodes = inventory.nodes.map((n, i) => ({ ...n, address: '10.0.0.' + (i + 1) + ':9443', online: i !== 2 }))
  const fetcher = vi.fn(async (url: RequestInfo | URL) => {
    if (url === '/api/nodes') return json({ nodes })
    if (url === '/api/nodes/node-a/resources?generation=4') return json({
      cpuPercent: 35, cpuCores: 8, memoryUsedBytes: 2 ** 30, memoryTotalBytes: 3 * 2 ** 30,
      diskUsedBytes: 1, diskTotalBytes: 10 * 2 ** 30, collectedAt: new Date().toISOString(),
    })
    return json({}, 503)
  })
  const { user } = nodesPage(fetcher)
  await screen.findByText('35% of 8 cores')
  expect(screen.getByText('2.0 GiB free')).toBeVisible()
  expect(screen.getByText('Resources unavailable')).toBeVisible()
  expect(screen.getByText('Offline')).toBeVisible()
  expect(fetcher).toHaveBeenCalledTimes(3)
  nodes[0].generation++
  await user.click(screen.getByRole('button', { name: 'Refresh nodes' }))
  await waitFor(() => expect(fetcher.mock.calls.map(([url]) => url)).toContain('/api/nodes/node-a/resources?generation=5'))
  expect(screen.queryByText('35% of 8 cores')).toBeNull()
})

it('only reveals an invitation bound to the submitted node and keeps it outside request caches', async () => {
  const token = 'node-a.1.' + 'a'.repeat(43)
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === '/api/nodes') return json({ nodes: [] })
    expect(url).toBe('/api/nodes/invitations')
    expect(init?.method).toBe('POST')
    return json({ nodeId: 'node-a', generation: 1, token, expiresAt: new Date(Date.now() + 60_000).toISOString() }, 201)
  })
  const { user, client } = nodesPage(fetcher)
  await user.click(screen.getByRole('button', { name: 'Invite node' }))
  await user.type(screen.getByLabelText('Node ID'), 'node-a')
  await user.type(screen.getByLabelText('Failure domain'), 'zone-a')
  await user.type(screen.getByLabelText('Private address and port'), '10.0.0.11:9443')
  await user.type(screen.getByLabelText('SHA-256 fingerprint'), 'f'.repeat(64))
  await user.click(screen.getByRole('button', { name: 'Create invitation' }))
  expect(await screen.findByLabelText('One-time invitation')).toHaveValue(token)
  expect(JSON.stringify(client.getQueriesData({}))).not.toContain(token)
  expect(client.getMutationCache().getAll()).toHaveLength(0)
  await user.click(screen.getByRole('button', { name: 'Dismiss token' }))
  expect(screen.queryByDisplayValue(token)).toBeNull()
})

it('opens the matching cluster from Projects without running lifecycle commands', async () => {
  const { server, data, fetcher, writes } = setupPrimary(undefined, undefined, true)
  data.respond = async url => url === '/api/ha/recoveries' ? json({ recoveries: [] }) :
    url === '/api/projects' ? json({ projects: [] }) : json({})
  mount(fetcher, true, true)
  expect(await screen.findByRole('link', { name: /team-1/ })).toHaveAttribute('href', '/projects/ha.' + server.id + '/overview')
  expect(screen.getByText('Prepared')).toBeVisible()
  expect(writes()).toHaveLength(0)
})
