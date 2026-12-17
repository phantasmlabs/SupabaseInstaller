import { screen, waitFor, within } from '@testing-library/react'
import { json, reservationId, serversPath, setupServer, trustPath, workspacesPath } from './haTestFixtures'
import type { HAWorkspace } from './types'

const prepare = serversPath + '/' + reservationId + '/workspace'
const id = 'd'.repeat(32)
const remove = workspacesPath + '/' + id
const verify = remove + '/verify'
const button = (name: string) => screen.getByRole('button', { name })
const panel = () => within(screen.getByRole('region', { name: 'Node workspaces' }))

function setup() {
  const fixture = setupServer()
  const { data, server, fetcher } = fixture
  data.servers = [server]
  const record: HAWorkspace = {
    id, serverId: server.id, manifestSha256: server.manifestSha256, state: 'ready',
    createdAt: server.createdAt, updatedAt: server.createdAt,
    members: server.members.map(({ seat, nodeId }, i) => ({
      seat, nodeId, state: 'verified', sha256: String(i + 1).repeat(64),
    })),
  }
  const reads = () => [workspacesPath, trustPath].map(path => fetcher.mock.calls.filter(([url]) => url === path).length)
  return { ...fixture, record, reads }
}

it.each([201, 200])('confirms empty workspaces, reads the planned roles and rechecks without touching certificates (HTTP %i)', async status => {
  const { user, open, data, record, reads, writes } = setup()
  data.respond = url => {
    if (url === prepare) {
      const extra = { ...record, path: 'private-path', files: 'private-file', members: [...record.members].reverse() }
      data.workspaces = [extra]
      return json(extra, status)
    }
    if (url === verify) return json(record)
    if (url === remove) {
      data.workspaces = []
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected route')
  }
  await screen.findByText('One primary, two standbys')
  expect(reads()).toEqual([0, 0])
  await open()
  await user.click(await screen.findByRole('button', { name: 'Prepare workspaces' }))
  const dialog = screen.getByRole('alertdialog', { name: 'Prepare node workspaces?' })
  expect(dialog).toHaveTextContent('empty pgdata, pgconfig and etcd directories for team-1')
  expect(dialog).toHaveTextContent('Seat A is reserved for primary initialization. Seats B and C will clone the primary at startup.')
  expect(dialog).toHaveTextContent('No containers start, no data is copied and no certificates change.')
  expect(dialog).toHaveTextContent('node-a · node-b · node-c')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Prepare workspaces'))
  await user.click(button('Confirm workspace preparation'))
  await screen.findByRole('button', { name: 'Recheck workspaces' })
  expect(button('Retire server')).toBeDisabled()
  expect(button('Install certificates')).toBeEnabled()
  expect(panel().queryByText(/private-|Expires|Expired/)).toBeNull()
  expect(panel().getByText(/fixed configuration for etcd, Patroni/)).toBeVisible()
  const rows = panel().getAllByRole('listitem')
  record.members.forEach((member, index) => {
    expect(rows[index]).toHaveTextContent('Seat ' + member.seat + ' · ' + member.nodeId)
    expect(rows[index]).toHaveTextContent(index === 0 ? 'Initialize primary' : 'Clone standby')
    expect(rows[index].textContent?.includes('Envoy writer')).toBe(index !== 1)
    expect(rows[index]).toHaveTextContent('Verified on preparation')
    expect(rows[index]).toHaveTextContent(member.sha256)
  })
  await user.click(button('Recheck workspaces'))
  await screen.findByText(/Workspaces matched on all three nodes at/)
  await user.click(button('Remove workspaces'))
  const cleanup = screen.getByRole('alertdialog', { name: 'Remove node workspaces?' })
  expect(cleanup).toHaveTextContent('only attempt to remove the empty directories and fixed configuration files created by this operation')
  expect(cleanup).toHaveTextContent('Initialized or non-empty data directories and existing databases are protected.')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(2)
  await user.click(button('Remove workspaces'))
  await user.click(button('Confirm workspace removal'))
  await screen.findByText('Workspaces removed from all three nodes.')
  expect(button('Retire server')).toBeEnabled()
  expect(reads()).toEqual([4, 1])
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [prepare, 'POST', undefined], [verify, 'POST', undefined], [remove, 'DELETE', undefined],
  ])
  for (const [, init] of writes()) {
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
    expect(init?.credentials).toBe('include')
  }
})

it('keeps certificates and persistent workspaces independent and requires both cleanups before retirement', async () => {
  const { user, open, data, record, reads, writes } = setup()
  const trustId = 'c'.repeat(32)
  data.workspaces = [record]
  data.trust = [{ ...record, id: trustId, state: 'installed', expiresAt: new Date(0).toISOString() }]
  data.respond = url => {
    if (url === trustPath + '/' + trustId) data.trust = []
    if (url === remove) data.workspaces = []
    return new Response(null, { status: 204 })
  }
  await open()
  await screen.findByText('Expired')
  expect(button('Recheck workspaces')).toBeEnabled()
  await user.click(button('Remove certificates'))
  await user.click(button('Confirm removal'))
  await screen.findByText('Certificates removed from all three nodes.')
  expect(button('Retire server')).toBeDisabled()
  expect(button('Install certificates')).toBeEnabled()
  expect(reads()).toEqual([1, 2])
  await user.click(button('Remove workspaces'))
  await user.click(button('Confirm workspace removal'))
  await screen.findByText('Workspaces removed from all three nodes.')
  expect(button('Retire server')).toBeEnabled()
  expect(reads()).toEqual([2, 2])
  expect(writes().map(([url]) => url)).toEqual([trustPath + '/' + trustId, remove])
})

it('recovers an interrupted operation and preserves non-empty directories while cleanup is pending', async () => {
  const { user, open, data, record, writes } = setup()
  data.respond = url => {
    if (url === prepare) {
      data.workspaces = [{ ...record, state: 'preparing', members: record.members.map((m, i) => i ? { ...m, state: 'pending' } : m) }]
      throw new TypeError('Interrupted response')
    }
    data.workspaces = [{ ...record, state: 'removing', members: record.members.map((m, i) => i ? { ...m, state: 'removed' } : m) }]
    return json({ error: { code: 'HA_WORKSPACE_CLEANUP_PENDING', message: 'untrusted-path' } }, 503)
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Prepare workspaces' }))
  await user.click(button('Confirm workspace preparation'))
  await screen.findByText('Workspace preparation could not be confirmed')
  expect(panel().getAllByText('Pending')).toHaveLength(2)
  expect(panel().queryByRole('button', { name: /Prepare|Recheck/ })).toBeNull()
  await user.click(button('Remove workspaces'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('This interrupts preparation.')
  await user.click(button('Confirm workspace removal'))
  await screen.findByText('Workspace removal could not be confirmed')
  expect(panel().getByText(/file ownership and whether the directories contain data. Preserve existing data./)).toBeVisible()
  expect(panel().queryByText('untrusted-path')).toBeNull()
  expect(panel().getAllByText('Removed')).toHaveLength(2)
  expect(button('Retire server')).toBeDisabled()
  expect(button('Install certificates')).toBeEnabled()
  data.respond = () => {
    data.workspaces = []
    return new Response(null, { status: 204 })
  }
  await user.click(button('Retry workspace cleanup'))
  await user.click(button('Confirm workspace removal'))
  await screen.findByText('Workspaces removed from all three nodes.')
  expect(button('Retire server')).toBeEnabled()
  expect(writes().map(([url]) => url)).toEqual([prepare, remove, remove])
})

it('rejects changed files or nodes, malformed state and a missing endpoint after confirmed support', async () => {
  const { user, open, data, record, writes } = setup()
  data.workspaces = [record]
  data.respond = () => json(record)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Recheck workspaces' }))
  await screen.findByText(/Workspaces matched on all three nodes at/)
  for (const changed of [
    { members: record.members.map(m => ({ ...m, sha256: '1'.repeat(64) })) },
    { serverId: 'e'.repeat(32) }, { state: 'installed', expiresAt: new Date(Date.now() + 5000).toISOString() },
  ]) {
    data.respond = () => json({ ...record, ...changed })
    await user.click(button('Recheck workspaces'))
    await screen.findByText('Workspace check failed')
    expect(panel().queryByText(/Workspaces matched/)).toBeNull()
  }
  data.workspaces = [{ ...record, members: record.members.map(m => ({ ...m, nodeId: 'other' })) }]
  await user.click(button('Refresh workspaces'))
  await screen.findByText('Workspaces do not match the server manifest')
  expect(panel().queryByRole('button', { name: 'Remove workspaces' })).toBeNull()
  data.workspaceStatus = 404
  await user.click(button('Refresh workspaces'))
  await screen.findByText('Workspace status unavailable')
  expect(button('Retire server')).toBeDisabled()
  expect(button('Install certificates')).toBeEnabled()
  expect(writes().map(([url]) => url)).toEqual(Array(4).fill(verify))
})

it('allows older Managers to manage certificates and retirement without workspace support', async () => {
  const { open, data, reads, writes } = setup()
  data.workspaceStatus = 404
  await open()
  await screen.findByText('This Manager does not support workspace preparation.')
  await waitFor(() => expect(button('Retire server')).toBeEnabled())
  expect(button('Install certificates')).toBeEnabled()
  expect(panel().queryByRole('button', { name: 'Prepare workspaces' })).toBeNull()
  expect(reads()).toEqual([1, 1])
  expect(writes()).toHaveLength(0)
})
