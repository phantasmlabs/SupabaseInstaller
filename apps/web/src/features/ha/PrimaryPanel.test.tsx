import { screen, waitFor } from '@testing-library/react'
import { json, reservationId, serversPath, setupPrimary as setup } from './haTestFixtures'

const start = serversPath + '/' + reservationId + '/primary'
const id = '1'.repeat(32)
const stop = '/api/ha/primaries/' + id
const verify = stop + '/verify'
const button = (name: string) => screen.getByRole('button', { name })

it('binds Patroni to the active etcd run and original database and serializes incompatible actions', async () => {
  const { data, user, open, primary, writes } = setup()
  let finish!: () => void
  const wait = new Promise<void>(resolve => { finish = resolve })
  data.respond = url => {
    if (url === start) {
      data.primaries = [primary]
      return wait.then(() => json(primary, 201))
    }
    if (url === verify) return json(primary)
    if (url === stop) {
      data.primaries = []
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected route')
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Start Patroni' }))
  const dialog = screen.getByRole('alertdialog')
  expect(dialog).toHaveTextContent('Start PostgreSQL on node-a using the initialized volumes')
  expect(dialog).toHaveTextContent('No standby will be cloned and no application port will be published')
  expect(dialog).toHaveTextContent('Strict synchronous replication may block writes')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Start Patroni'))
  await user.click(button('Confirm Patroni startup'))
  expect(button('Stop etcd')).toBeDisabled()
  expect(button('Recheck offline volumes')).toBeDisabled()
  finish()
  await screen.findByText('Primary running')
  await waitFor(() => expect(button('Recheck Patroni')).toBeEnabled())
  expect(button('Stop etcd')).toBeDisabled()
  expect(button('Recheck offline volumes')).toBeDisabled()
  await user.click(button('Recheck Patroni'))
  await waitFor(() => expect(button('Stop Patroni')).toBeEnabled())
  await screen.findByText(/Primary verified at/)
  await user.click(button('Stop Patroni'))
  await user.click(button('Confirm Patroni shutdown'))
  await screen.findByText('Patroni stopped. The database volumes were preserved.')
  expect(button('Stop etcd')).toBeEnabled()
  expect(button('Recheck offline volumes')).toBeEnabled()
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [start, 'POST', undefined], [verify, 'POST', undefined], [stop, 'DELETE', undefined],
  ])
  for (const [, init] of writes()) expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
})

it('recovers an interrupted shutdown after certificate expiry', async () => {
  const { data, user, open, primary, writes } = setup(-1)
  data.primaries = [primary]
  data.respond = () => {
    data.primaries = [{ ...primary, state: 'stopping' }]
    return json({ error: { code: 'HA_PRIMARY_CLEANUP_PENDING', message: 'private-path' } }, 503)
  }
  await open()
  await screen.findByText('Primary running')
  expect(button('Recheck Patroni')).toBeDisabled()
  await user.click(button('Stop Patroni'))
  await user.click(button('Confirm Patroni shutdown'))
  await screen.findByText('Patroni shutdown could not be confirmed')
  expect(screen.queryByText('private-path')).toBeNull()
  expect(screen.getByText(/Restore the original Agent and retry shutdown/)).toBeInTheDocument()
  expect(button('Stop etcd')).toBeDisabled()
  data.respond = () => {
    data.primaries = [{ ...primary, state: 'stopped' }]
    return new Response(null, { status: 204 })
  }
  await user.click(button('Retry Patroni shutdown'))
  await user.click(button('Confirm Patroni shutdown'))
  await screen.findByText('Patroni stopped. The database volumes were preserved.')
  expect(button('Start Patroni')).toBeDisabled()
  expect(button('Stop etcd')).toBeEnabled()
  expect(writes().map(([url]) => url)).toEqual([stop, stop])
})

it('requires an initialized database before offering startup', async () => {
  const { data, open, seed } = setup()
  data.seeds = [{ ...seed, state: 'initializing', systemId: '' }]
  await open()
  await screen.findByText('Initialization pending')
  expect(screen.queryByRole('button', { name: 'Start Patroni' })).toBeNull()
})

it('disables conflicting actions on a mismatched database, duplicate status or uncertain response', async () => {
  const { data, user, open, primary, writes } = setup()
  data.primaries = [{ ...primary, systemId: '1' }]
  await open()
  await screen.findByText('Cannot confirm Patroni status')
  for (const records of [[primary, primary], [{ ...primary, dcsId: '2'.repeat(32) }], [{ ...primary, systemId: '18446744073709551616' }]]) {
    data.primaries = records
    await user.click(button('Refresh Patroni'))
    await waitFor(() => expect(button('Refresh Patroni')).toBeEnabled())
    expect(button('Stop etcd')).toBeDisabled()
    expect(button('Recheck offline volumes')).toBeDisabled()
    expect(screen.queryByRole('button', { name: 'Stop Patroni' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Start Patroni' })).toBeNull()
  }
  expect(writes()).toHaveLength(0)
})

it('handles a lost startup response and refuses an incorrect verification receipt', async () => {
  const { data, user, open, primary } = setup()
  data.respond = () => {
    data.primaries = [primary]
    return json({ error: { code: 'HA_PRIMARY_FAILED', message: 'private-error' } }, 502)
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Start Patroni' }))
  await user.click(button('Confirm Patroni startup'))
  await screen.findByText('Patroni startup could not be confirmed')
  expect(screen.queryByText('private-error')).toBeNull()
  expect(button('Stop etcd')).toBeDisabled()
  data.respond = () => json({ ...primary, seedId: '4'.repeat(32) })
  await user.click(button('Recheck Patroni'))
  await screen.findByText('Primary check failed')
  expect(screen.queryByText(/Primary verified at/)).toBeNull()
})

it('retains offline verification on a Manager without Patroni support', async () => {
  const { data, open } = setup()
  data.primaryStatus = 404
  await open()
  await screen.findByText('This Manager does not support Patroni startup.')
  expect(button('Recheck offline volumes')).toBeEnabled()
  expect(button('Stop etcd')).toBeEnabled()
})
