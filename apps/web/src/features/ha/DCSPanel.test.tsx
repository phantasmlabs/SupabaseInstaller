import { screen, waitFor, within } from '@testing-library/react'
import { json, reservationId, serversPath, setupDCS as setup } from './haTestFixtures'

const start = serversPath + '/' + reservationId + '/dcs'
const id = 'f'.repeat(32)
const stop = '/api/ha/dcs/' + id
const verify = stop + '/verify'
const button = (name: string) => screen.getByRole('button', { name })
const panel = () => within(screen.getByRole('region', { name: 'etcd members' }))

it('confirms the persistent effects, starts, verifies and stops only etcd', async () => {
  const { user, open, data, run, writes } = setup()
  data.respond = url => {
    if (url === start) {
      data.dcs = [run]
      return json(run, 201)
    }
    if (url === verify) return json(run)
    if (url === stop) {
      data.dcs = []
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected action')
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Start etcd' }))
  const dialog = screen.getByRole('alertdialog', { name: 'Start all three etcd members?' })
  expect(dialog).toHaveTextContent('Each Agent will write persistent data.')
  expect(dialog).toHaveTextContent('Even after shutdown, this data blocks workspace cleanup and server retirement.')
  expect(dialog).toHaveTextContent('PostgreSQL will stay off and application traffic will remain disabled.')
  expect(dialog).toHaveTextContent('node-a · node-b · node-c')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Start etcd'))
  await user.click(button('Confirm etcd startup'))
  await screen.findByText('Running')
  await waitFor(() => expect(button('Recheck etcd')).toBeEnabled())
  expect(panel().getAllByText('Started')).toHaveLength(3)
  expect(button('Remove certificates')).toBeDisabled()
  expect(button('Remove workspaces')).toBeDisabled()
  await user.click(button('Recheck etcd'))
  await waitFor(() => expect(button('Stop etcd')).toBeEnabled())
  await user.click(button('Stop etcd'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('Manager keeps the data directories')
  await user.click(button('Confirm etcd shutdown'))
  await screen.findByText('All three etcd members stopped. Data was preserved.')
  expect(button('Retire server')).toBeDisabled()
  expect(button('Remove certificates')).toBeEnabled()
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [start, 'POST', undefined], [verify, 'POST', undefined], [stop, 'DELETE', undefined],
  ])
  for (const [, init] of writes()) {
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
    expect(init?.credentials).toBe('include')
  }
})

it('allows shutdown after certificate expiry and recovers a partial stop without exposing response details', async () => {
  const { user, open, data, run, writes } = setup(-1)
  data.dcs = [run]
  data.respond = () => {
    data.dcs = [{ ...run, state: 'stopping', members: run.members.map((m, i) => i ? { ...m, state: 'stopped' } : m) }]
    return json({ error: { code: 'HA_DCS_CLEANUP_PENDING', message: 'private-path' } }, 503)
  }
  await open()
  await screen.findByRole('button', { name: 'Stop etcd' })
  expect(button('Recheck etcd')).toBeDisabled()
  await user.click(button('Stop etcd'))
  await user.click(button('Confirm etcd shutdown'))
  await screen.findByText('etcd shutdown could not be confirmed')
  expect(panel().queryByText('private-path')).toBeNull()
  expect(panel().getAllByText('Stopped')).toHaveLength(2)
  expect(button('Remove certificates')).toBeDisabled()
  data.respond = () => {
    data.dcs = []
    return new Response(null, { status: 204 })
  }
  await user.click(button('Retry etcd shutdown'))
  await user.click(button('Confirm etcd shutdown'))
  await screen.findByText('All three etcd members stopped. Data was preserved.')
  expect(button('Start etcd')).toBeDisabled()
  expect(writes().map(([url]) => url)).toEqual([stop, stop])
})

it('rejects insufficient certificate life and mismatched or unavailable run receipts', async () => {
  const { user, open, data, run, writes } = setup(600_000)
  await open()
  await screen.findByText(/Startup requires more than 10 minutes/)
  expect(button('Start etcd')).toBeDisabled()
  data.dcs = [{ ...run, trustId: '9'.repeat(32) }]
  await user.click(button('Refresh etcd'))
  await screen.findByText('Cannot confirm etcd status')
  expect(panel().queryByRole('button', { name: 'Stop etcd' })).toBeNull()
  data.dcsStatus = 404
  await user.click(button('Refresh etcd'))
  await waitFor(() => expect(button('Refresh etcd')).toBeEnabled())
  expect(button('Remove workspaces')).toBeDisabled()
  expect(writes()).toHaveLength(0)
})

it('preserves existing file operations on a Manager without etcd startup', async () => {
  const { open, data } = setup()
  data.dcsStatus = 404
  await open()
  await screen.findByText('This Manager does not support etcd startup.')
  expect(button('Remove certificates')).toBeEnabled()
  expect(button('Remove workspaces')).toBeEnabled()
})
