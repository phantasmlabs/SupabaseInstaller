import { screen, waitFor } from '@testing-library/react'
import { json, reservationId, serversPath, setupDCS } from './haTestFixtures'
import type { HASeed } from './types'

const initialize = serversPath + '/' + reservationId + '/seed'
const verify = initialize + '/verify'
const button = (name: string) => screen.getByRole('button', { name })

function setup(remaining?: number) {
  const fixture = setupDCS(remaining)
  const { data, run } = fixture
  data.dcs = [run]
  const seed: HASeed = {
    id: '8'.repeat(32), serverId: run.serverId, workspaceId: run.workspaceId, dcsId: run.id,
    manifestSha256: run.manifestSha256, state: 'initialized', systemId: '18446744073709551615',
    createdAt: run.createdAt, updatedAt: run.updatedAt,
  }
  return { ...fixture, seed }
}

it('confirms offline initialization and checks the exact 64-bit identity without sending credentials from the browser', async () => {
  const { data, open, user, writes, seed } = setup()
  let finish!: () => void
  const wait = new Promise<void>(resolve => { finish = resolve })
  data.respond = url => {
    if (url === initialize) {
      data.seeds = [seed]
      return wait.then(() => json(seed, 201))
    }
    if (url === verify) return json(seed)
    throw new Error('unexpected action')
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Initialize PostgreSQL' }))
  const dialog = screen.getByRole('alertdialog')
  expect(dialog).toHaveTextContent('database password and JWT secret')
  expect(dialog).toHaveTextContent('node-a over mutual TLS')
  expect(dialog).toHaveTextContent('blocks workspace cleanup and server retirement')
  expect(dialog).toHaveTextContent('No standby will be cloned')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Initialize PostgreSQL'))
  await user.click(button('Confirm initialization'))
  expect(button('Stop etcd')).toBeDisabled()
  finish()
  await screen.findByText(seed.systemId)
  await waitFor(() => expect(button('Recheck offline volumes')).toBeEnabled())
  await user.click(button('Recheck offline volumes'))
  await screen.findByText(/Offline database volumes confirmed/)
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [initialize, 'POST', undefined], [verify, 'POST', undefined],
  ])
  for (const [, init] of writes()) {
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
    expect(init?.credentials).toBe('include')
  }
})

it('retries a pending operation after an etcd restart and refuses mismatched verification', async () => {
  const { data, open, user, seed } = setup()
  seed.dcsId = '7'.repeat(32)
  data.seeds = [{ ...seed, state: 'initializing', systemId: '' }]
  data.respond = () => {
    data.seeds = [seed]
    return json(seed)
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Retry initialization' }))
  await user.click(button('Confirm initialization'))
  await screen.findByText(seed.systemId)
  data.respond = () => json({ ...seed, systemId: '3', private: 'do-not-render' })
  await waitFor(() => expect(button('Recheck offline volumes')).toBeEnabled())
  await user.click(button('Recheck offline volumes'))
  await screen.findByText('Offline volume check failed')
  expect(screen.queryByText('do-not-render')).toBeNull()
  expect(screen.queryByText(/Offline database volumes confirmed/)).toBeNull()
})

it('rejects unsigned integer overflow, mismatched workspaces and expiring credentials', async () => {
  const { data, open, user, seed, writes } = setup(600_000)
  await open()
  expect(await screen.findByRole('button', { name: 'Initialize PostgreSQL' })).toBeDisabled()
  data.seeds = [{ ...seed, systemId: '18446744073709551616' }]
  await user.click(button('Refresh initialization'))
  await screen.findByText('Cannot confirm PostgreSQL identity')
  data.seeds = [{ ...seed, workspaceId: '6'.repeat(32) }]
  await user.click(button('Refresh initialization'))
  await waitFor(() => expect(button('Refresh initialization')).toBeEnabled())
  expect(screen.queryByText(seed.systemId)).toBeNull()
  expect(writes()).toHaveLength(0)
})

it('keeps etcd shutdown available when initialization is unsupported', async () => {
  const { data, open } = setup()
  data.seedStatus = 404
  await open()
  await screen.findByText('This Manager does not support PostgreSQL initialization.')
  expect(button('Stop etcd')).toBeEnabled()
})

it('disables offline checks after expiry and hides the panel without a running quorum', async () => {
  const { data, open, user, run, seed, writes } = setup(-1)
  data.seeds = [seed]
  await open()
  expect(await screen.findByRole('button', { name: 'Recheck offline volumes' })).toBeDisabled()
  data.dcs = [{ ...run, state: 'stopping' }]
  await user.click(button('Refresh etcd'))
  await screen.findByText('Shutdown pending')
  expect(screen.queryByRole('region', { name: 'PostgreSQL initialization' })).toBeNull()
  expect(writes()).toHaveLength(0)
})

it('recovers the pending record after a lost response without leaking server details', async () => {
  const { data, open, user, seed, writes } = setup()
  data.respond = () => {
    data.seeds = [{ ...seed, state: 'initializing', systemId: '' }]
    return json({ error: { code: 'HA_SEED_FAILED', message: 'private-seed-detail' } }, 502)
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Initialize PostgreSQL' }))
  await user.click(button('Confirm initialization'))
  await screen.findByText('Initialization could not be confirmed')
  expect(screen.queryByText('private-seed-detail')).toBeNull()
  expect(button('Retry initialization')).toBeEnabled()
  expect(writes()).toHaveLength(1)
})
