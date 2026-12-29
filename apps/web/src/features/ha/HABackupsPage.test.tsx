import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Routes, Route } from 'react-router-dom'
import { HABackupsPage } from './HABackupsPage'
import { PreflightPage } from './PreflightPage'
import { inventory, json } from './haTestFixtures'

function show(enabled = true, revision = 3, clusterEdition = enabled) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  client.setQueryData(['session'], { haPreflight: enabled, clusterEdition })
  const fetcher = vi.fn(async (url: RequestInfo | URL) => {
    if (url === '/api/projects') return json({ projects: [
      { id: 'bee', name: 'Bee', configurationRevision: 3 },
      { id: 'bird', name: 'Bird', configurationRevision: 1 },
      { id: 'other', name: 'Other', deployment: { mode: 'ha' } },
    ] })
    if (url === '/api/ha/preflight') return json({ ...inventory, sources: [{ id: 'bee', slug: 'bee-db', revision }] })
    if (url === '/api/projects/bee/backups') return json({ enabled: true, jobs: [
      { status: 'SUCCEEDED', scope: 'local', operationId: 'foreign', backup: { scope: 'local', projectId: 'bird', backupId: 'foreign', revision: 3, createdAt: '2026-12-14T01:00:00Z' } },
      { status: 'SUCCEEDED', scope: 'local', operationId: 'stale', backup: { scope: 'local', projectId: 'bee', backupId: 'stale', revision: 2, createdAt: '2026-12-14T01:00:00Z' } },
      { status: 'SUCCEEDED', scope: 'local', operationId: 'point', backup: { scope: 'local', projectId: 'bee', backupId: 'point', revision: 3, createdAt: '2026-12-13T01:00:00Z' } },
    ] })
    return json({ error: { message: 'offline' } }, 503)
  })
  vi.stubGlobal('fetch', fetcher)
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/ha/backups']}>
    <Routes><Route path="/ha/backups" element={<HABackupsPage />} /><Route path="/ha/preflight" element={<PreflightPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  return fetcher
}

it('keeps the standalone route closed', () => {
  const fetcher = show(false)
  expect(fetcher).not.toHaveBeenCalled()
  expect(screen.getByText('Page not found')).toBeVisible()
})

it('keeps shared backups and nodes without polling native policy or offering migration', async () => {
  const fetcher = show(false, 3, true)
  await screen.findByText(/Backup history unavailable/)
  expect(screen.getByRole('link', { name: 'Nodes' })).toHaveAttribute('href', '/ha/nodes')
  expect(screen.queryByRole('link', { name: /Operations|Cluster preflight|Review migration source/ })).toBeNull()
  expect(fetcher.mock.calls.some(([url]) => String(url).startsWith('/api/ha/'))).toBe(false)
})

it.each([3, 4])('isolates missing histories and checks revision %s before loading the draft', async revision => {
  const user = userEvent.setup()
  const fetcher = show(true, revision)
  await screen.findByText(/Backup history unavailable/)
  expect(screen.queryByText('Other')).toBeNull()
  const card = screen.getByLabelText('Bee')
  expect(within(card).getByRole('link', { name: 'Manage backups' })).toHaveAttribute('href', '/projects/bee/backups')
  await user.click(await screen.findByRole('link', { name: 'Review migration source' }))
  await screen.findByText(revision === 3 ? /Migration source · bee-db · point/ : /selected backup source has changed/)
  if (revision !== 3) {
    expect(screen.getByRole('button', { name: 'Run preflight' })).toBeDisabled()
    expect(screen.getByRole('link', { name: 'Review the current recovery points' })).toHaveAttribute('href', '/ha/backups')
  }
  expect(fetcher.mock.calls.every(([url]) => !String(url).includes('/other/'))).toBe(true)
})
