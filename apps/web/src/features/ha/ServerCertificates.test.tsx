import { screen, waitFor, within } from '@testing-library/react'
import { json, reservationId, serversPath, setupServer, trustPath, workspacesPath } from './haTestFixtures'
import type { HATrust } from './types'

const install = serversPath + '/' + reservationId + '/trust'
const id = 'c'.repeat(32)
const remove = trustPath + '/' + id
const verify = remove + '/verify'
const button = (name: string) => screen.getByRole('button', { name })
const panel = () => within(screen.getByRole('region', { name: 'etcd and PostgreSQL certificates' }))

function setup() {
  const fixture = setupServer()
  const { data, server } = fixture
  data.servers = [server]
  const record: HATrust = {
    id, serverId: server.id, manifestSha256: server.manifestSha256, state: 'installed',
    createdAt: server.createdAt, updatedAt: server.createdAt, expiresAt: new Date(Date.now() + 86100000).toISOString(),
    members: server.members.map(({ seat, nodeId }, i) => ({
      seat, nodeId, state: 'verified', sha256: String(i + 1).repeat(64),
    })),
  }
  return { ...fixture, record, reads: () => fixture.fetcher.mock.calls.filter(([url]) => url === trustPath).length }
}

it.each([201, 200])('confirms installation and removal and rechecks all three nodes without sending key material (HTTP %i)', async status => {
  const { user, open, data, record, reads, writes } = setup()
  data.respond = url => {
    if (url === install) {
      const extra = { ...record, files: { key: 'never-display' }, members: record.members.map(m => ({ ...m, privateKey: 'never-display' })) }
      data.trust = [extra]
      return json(extra, status)
    }
    if (url === verify) return json(record)
    if (url === remove) {
      data.trust = []
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected route')
  }
  await screen.findByText('One primary, two standbys')
  expect(reads()).toBe(0)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Install certificates' }))
  const dialog = screen.getByRole('alertdialog', { name: 'Install etcd and PostgreSQL certificates?' })
  expect(dialog).toHaveTextContent('short-lived etcd and PostgreSQL certificates for team-1')
  expect(dialog).toHaveTextContent('Each node receives only its own private keys.')
  expect(dialog).toHaveTextContent('No database starts and no traffic is switched.')
  expect(dialog).toHaveTextContent('node-a · node-b · node-c')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Install certificates'))
  await user.click(button('Confirm installation'))
  await screen.findByText('Installed')
  expect(button('Retire server')).toBeDisabled()
  expect(panel().queryByText(/never-display/)).toBeNull()
  expect(panel().getByText(/Expires on all nodes/)).toHaveAttribute('datetime', record.expiresAt)
  const rows = panel().getAllByRole('listitem')
  record.members.forEach((member, index) => {
    expect(rows[index]).toHaveTextContent('Seat ' + member.seat + ' · ' + member.nodeId)
    expect(rows[index]).toHaveTextContent('Verified on install')
    expect(rows[index]).toHaveTextContent(member.sha256)
  })
  await user.click(button('Recheck certificates'))
  await screen.findByText(/Certificates matched on all three nodes at/)
  await user.click(button('Remove certificates'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('remove the certificate files and private keys for team-1')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(2)
  await user.click(button('Remove certificates'))
  await user.click(button('Confirm removal'))
  await screen.findByText('Certificates removed from all three nodes.')
  expect(button('Retire server')).toBeEnabled()
  expect(button('Install certificates')).toBeEnabled()
  expect(reads()).toBe(4)
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [install, 'POST', undefined], [verify, 'POST', undefined], [remove, 'DELETE', undefined],
  ])
  for (const [, init] of writes()) {
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
    expect(init?.credentials).toBe('include')
  }
})

it('does not query certificates or workspaces for an unprepared or retired identity', async () => {
  const { user, open, data, server, reads, fetcher } = setup()
  data.servers = []
  await open()
  await screen.findByRole('button', { name: 'Prepare server' })
  data.servers = [{ ...server, state: 'retired' }]
  await user.click(button('Refresh allocations'))
  await screen.findByText('Retired')
  expect(screen.queryByRole('region', { name: 'etcd and PostgreSQL certificates' })).toBeNull()
  expect(reads()).toBe(0)
  expect(fetcher.mock.calls.some(([url]) => url === workspacesPath)).toBe(false)
})

it.each([404, 405])('retains retirement on an older Manager without the certificate endpoint (%i)', async status => {
  const { open, data, writes } = setup()
  data.trustStatus = status
  await open()
  await screen.findByText(/Manager does not support certificate installation/)
  expect(button('Retire server')).toBeEnabled()
  expect(panel().queryByRole('button', { name: 'Install certificates' })).toBeNull()
  expect(writes()).toHaveLength(0)
})

it('reconciles an interrupted installation and retries incomplete cleanup without issuing a second set', async () => {
  const { user, open, data, record, writes } = setup()
  data.respond = url => {
    if (url === install) {
      data.trust = [{ ...record, state: 'installing', members: record.members.map((m, i) => i ? { ...m, state: 'pending' } : m) }]
      throw new TypeError('lost response')
    }
    data.trust = [{ ...record, state: 'removing', members: record.members.map((m, i) => i ? { ...m, state: 'removed' } : m) }]
    return json({ error: { code: 'HA_TRUST_CLEANUP_PENDING' } }, 503)
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Install certificates' }))
  await user.click(button('Confirm installation'))
  await screen.findByText('Certificate installation could not be confirmed')
  expect(panel().getAllByText('Pending')).toHaveLength(2)
  expect(panel().queryByRole('button', { name: /Recheck|Install/ })).toBeNull()
  expect(button('Retire server')).toBeDisabled()
  await user.click(button('Remove certificates'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('This interrupts installation.')
  await user.click(button('Confirm removal'))
  await screen.findByText('Certificate removal could not be confirmed')
  expect(panel().getAllByText('Removed')).toHaveLength(2)
  expect(panel().getByText('Cleanup pending')).toBeVisible()
  expect(button('Retire server')).toBeDisabled()
  data.respond = () => {
    data.trust = []
    return new Response(null, { status: 204 })
  }
  await user.click(button('Retry certificate cleanup'))
  await user.click(button('Confirm removal'))
  await screen.findByText('Certificates removed from all three nodes.')
  expect(button('Retire server')).toBeEnabled()
  expect(writes().map(([url]) => url)).toEqual([install, remove, remove])
})

it('blocks retirement after a failed status refresh and refuses malformed or mismatched records', async () => {
  const { user, open, data, record, writes } = setup()
  data.trust = [record]
  await open()
  await screen.findByText('Installed')
  for (const status of [503, 404]) {
    data.trustStatus = status
    await user.click(button('Refresh certificates'))
    await screen.findByText('Certificate status unavailable')
    expect(button('Retire server')).toBeDisabled()
    expect(panel().queryByRole('button', { name: /Remove|Install/ })).toBeNull()
  }
  data.trustStatus = 200
  for (const invalid of [
    [record, record], [{ ...record, id: 'bad/id' }], [{ ...record, members: record.members.slice(1) }],
    [{ ...record, members: record.members.map(m => ({ ...m, sha256: 'invalid' })) }],
  ]) {
    data.trust = invalid
    await user.click(button('Refresh certificates'))
    expect(panel().getByText('Certificate status unavailable')).toBeVisible()
    expect(button('Retire server')).toBeDisabled()
  }
  data.trust = [{ ...record, manifestSha256: '1'.repeat(64) }]
  await user.click(button('Refresh certificates'))
  await screen.findByText('Certificates do not match the server manifest')
  expect(button('Retire server')).toBeDisabled()
  expect(panel().queryByRole('button', { name: /Remove|Install/ })).toBeNull()
  data.trust = []
  await user.click(button('Refresh certificates'))
  await waitFor(() => expect(button('Retire server')).toBeEnabled())
  expect(writes()).toHaveLength(0)
})

it('discards a successful recheck on any wrong operation, manifest, node, digest or expiry and allows expired cleanup', async () => {
  const { user, open, data, record, writes } = setup()
  data.trust = [record]
  data.respond = () => json(record)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Recheck certificates' }))
  await screen.findByText(/Certificates matched on all three nodes at/)
  const expired = { ...record, expiresAt: new Date(Date.now() - 60_000).toISOString() }
  for (const changed of [
    { id: 'd'.repeat(32) }, { serverId: 'd'.repeat(32) }, { manifestSha256: 'f'.repeat(64) },
    { members: record.members.map(m => ({ ...m, nodeId: 'other' })) },
    { members: record.members.map(m => ({ ...m, sha256: '0'.repeat(64) })) }, expired,
  ]) {
    data.respond = () => json({ ...record, ...changed })
    await user.click(button('Recheck certificates'))
    await screen.findByText('Certificate check failed')
    expect(panel().queryByText(/Certificates matched/)).toBeNull()
  }
  data.trust = [expired]
  await user.click(button('Refresh certificates'))
  await screen.findByText('Expired')
  expect(panel().queryByRole('button', { name: 'Recheck certificates' })).toBeNull()
  expect(button('Remove certificates')).toBeEnabled()
  expect(button('Retire server')).toBeDisabled()
  expect(writes().map(([url]) => url)).toEqual(Array(7).fill(verify))
})

it('gives upgrade guidance without echoing an Agent error or retrying a failed install', async () => {
  const { user, open, data, reads, writes } = setup()
  data.respond = () => json({ error: { code: 'HA_TRUST_UNSUPPORTED', message: 'never-display' } }, 409)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Install certificates' }))
  await user.click(button('Confirm installation'))
  await screen.findByText('Update all three Agents before installing certificates.')
  expect(panel().queryByText(/never-display/)).toBeNull()
  expect(reads()).toBe(2)
  expect(writes()).toHaveLength(1)
  expect(button('Retire server')).toBeEnabled()
})
